package nt8watchlog

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAppendAndReadFrom(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	p := Path(dir)
	evs, off, bad, err := ReadFrom(p, 0)
	if err != nil || len(evs) != 0 || off != 0 || bad != 0 {
		t.Fatalf("missing file: %v %d %d %v", evs, off, bad, err)
	}
	at := time.Date(2026, 12, 5, 19, 18, 0, 0, time.UTC)
	if err := Append(p, Event{ID: "a1", Kind: KindStarted, At: at, Text: "NT8 was closed — started it again at 13:18 CT"}); err != nil {
		t.Fatal(err)
	}
	evs, off, _, err = ReadFrom(p, 0)
	if err != nil || len(evs) != 1 || evs[0].Key() != "nt8-started|a1" || off == 0 {
		t.Fatalf("one event: %+v off=%d err=%v", evs, off, err)
	}
	// a second append is read from the remembered offset only
	if err := Append(p, Event{ID: "a2", Kind: KindStartFailed, At: at, Text: "NT8 could not be started"}); err != nil {
		t.Fatal(err)
	}
	evs2, off2, _, _ := ReadFrom(p, off)
	if len(evs2) != 1 || evs2[0].ID != "a2" || off2 <= off {
		t.Fatalf("incremental read: %+v off2=%d", evs2, off2)
	}
	// a partial line (a write in flight) is left for the next read
	f, _ := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0o600)
	f.WriteString(`{"id":"a3","kind":"nt8-started"`)
	f.Close()
	evs3, off3, _, _ := ReadFrom(p, off2)
	if len(evs3) != 0 || off3 != off2 {
		t.Fatalf("partial line must wait: %+v off3=%d off2=%d", evs3, off3, off2)
	}
	// a file shorter than the offset (replaced) restarts at 0
	q := filepath.Join(dir, "other.jsonl")
	Append(q, Event{ID: "b1", Kind: KindRecovered, At: at, Text: "x"})
	evs4, _, _, _ := ReadFrom(q, 1<<20)
	if len(evs4) != 1 {
		t.Fatalf("shorter file must restart at 0: %+v", evs4)
	}
}

func TestAppendRefusesBadEvents(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	p := Path(t.TempDir())
	at := time.Now()
	for name, e := range map[string]Event{
		"no id":        {Kind: KindStarted, At: at, Text: "x"},
		"no kind":      {ID: "1", At: at, Text: "x"},
		"no text":      {ID: "1", Kind: KindStarted, At: at},
		"no time":      {ID: "1", Kind: KindStarted, Text: "x"},
		"pipe in id":   {ID: "1|2", Kind: KindStarted, At: at, Text: "x"},
		"newline kind": {ID: "1", Kind: "a\nb", At: at, Text: "x"},
	} {
		if Append(p, e) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestFresh(t *testing.T) {
	now := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	if !Fresh(Event{At: now.Add(-29 * time.Minute)}, now) {
		t.Fatal("29 min old must be fresh")
	}
	if Fresh(Event{At: now.Add(-31 * time.Minute)}, now) {
		t.Fatal("31 min old must be stale")
	}
	if Fresh(Event{}, now) {
		t.Fatal("no time is never fresh")
	}
}
