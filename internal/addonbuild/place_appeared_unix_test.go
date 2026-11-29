//go:build unix

package addonbuild

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// final review P3-4 (mutant M6): a VL.AddOn.dll that APPEARS while Place copies and
// checks the new bytes (someone, or NinjaTrader's own compile, wrote one) is never
// renamed over: the place is refused, the file that appeared stays as it is, and the
// verified temp is moved aside (never left in bin\Custom, never deleted).
//
// The source is a FIFO: Place's copy blocks on it until the writer below opens it, and
// the writer creates VL.AddOn.dll BEFORE it sends the bytes and closes. So the file
// appears after Place's first look (nothing there) and before its rename, every run.
func TestPlaceRefusesADLLThatAppearedDuringThePlace(t *testing.T) {
	docs, custom, plain := placeFixture(t, "new dll")
	sum, _ := sha256File(plain)
	src := filepath.Join(filepath.Dir(plain), "fifo.dll")
	if err := syscall.Mkfifo(src, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	dest := filepath.Join(custom, "VL.AddOn.dll")
	done := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(src, os.O_WRONLY, 0) // blocks until Place opens the source
		if err != nil {
			done <- err
			return
		}
		werr := os.WriteFile(dest, []byte("appeared during the place"), 0o644)
		if _, err := f.WriteString("new dll"); err != nil && werr == nil {
			werr = err
		}
		if err := f.Close(); err != nil && werr == nil {
			werr = err
		}
		done <- werr
	}()
	b, err := Place(Config{DocsDir: docs}, src, sum, "job-m6")
	if werr := <-done; werr != nil {
		t.Fatal(werr)
	}
	if err == nil || !strings.Contains(err.Error(), "appeared during the place") {
		t.Fatalf("Place = %q, %v; want refused: a VL.AddOn.dll appeared during the place", b, err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "appeared during the place" {
		t.Fatalf("VL.AddOn.dll holds %q, want the file that appeared, untouched", got)
	}
	if !hasBody(contentsUnder(t, filepath.Join(docs, "vl-addon-backups", "job-m6")), "new dll") {
		t.Fatalf("the verified temp was not moved aside into the job's backup dir: %v", contentsUnder(t, docs))
	}
	ents, _ := os.ReadDir(custom)
	for _, e := range ents {
		if e.Name() != ".keep" && e.Name() != "VL.AddOn.dll" {
			t.Fatalf("bin\\Custom holds %q after the refused place, want no temp left behind", e.Name())
		}
	}
}
