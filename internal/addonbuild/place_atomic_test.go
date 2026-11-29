package addonbuild

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// review P3-4 (fix/addon-builder-nt8-819-1125): Place used to copy straight onto
// bin\Custom\VL.AddOn.dll with O_TRUNC, so a copy or a sha256 check that failed left
// a partial or wrong file AS VL.AddOn.dll, and returned "" so the worker recorded no
// backup to restore. Now the new bytes go to a temp file in the same folder and are
// renamed over VL.AddOn.dll only after their sha256 verifies; a failure leaves no new
// bytes under that name (the temp is moved aside, never deleted) and returns the
// backup dir it already made, together with the error.
func TestPlaceFailedVerifyLeavesNoNewBytesAndReturnsTheBackup(t *testing.T) {
	root := t.TempDir()
	docs := mkNT8(t, root, "alice", true)
	custom := filepath.Join(docs, "bin", "Custom")
	dest := filepath.Join(custom, "VL.AddOn.dll")
	if err := os.WriteFile(dest, []byte("old dll"), 0o644); err != nil {
		t.Fatal(err)
	}
	newDll := filepath.Join(root, "new", "VL.AddOn.dll")
	if err := os.MkdirAll(filepath.Dir(newDll), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newDll, []byte("new dll"), 0o644); err != nil {
		t.Fatal(err)
	}

	backup, err := Place(Config{DocsDir: docs}, newDll, "deadbeef", "job-v")
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("err = %v, want sha256 mismatch", err)
	}
	want := filepath.Join(docs, "vl-addon-backups", "job-v")
	if backup != want {
		t.Fatalf("a failed place returned backup %q, want %q (the old DLL was already moved there: the caller must be able to restore it)", backup, want)
	}
	if b, rerr := os.ReadFile(filepath.Join(want, "VL.AddOn.dll")); rerr != nil || string(b) != "old dll" {
		t.Fatalf("backup holds %q (err %v), want the old dll", b, rerr)
	}
	if b, rerr := os.ReadFile(dest); rerr == nil {
		t.Fatalf("VL.AddOn.dll holds %q after a failed place, want no new bytes under that name", b)
	}
	ents, _ := os.ReadDir(custom)
	for _, e := range ents {
		if e.Name() != ".keep" {
			t.Fatalf("bin\\Custom holds %q after a failed place, want nothing left behind (the temp is moved aside)", e.Name())
		}
	}
}

// A successful place goes through a temp file and a rename: no temp remains, the
// new bytes are VL.AddOn.dll.
func TestPlaceSucceedsThroughARenameAndLeavesNoTemp(t *testing.T) {
	root := t.TempDir()
	docs := mkNT8(t, root, "alice", true)
	custom := filepath.Join(docs, "bin", "Custom")
	newDll := filepath.Join(root, "new", "VL.AddOn.dll")
	if err := os.MkdirAll(filepath.Dir(newDll), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newDll, []byte("new dll"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, _ := sha256File(newDll)
	if _, err := Place(Config{DocsDir: docs}, newDll, sum, "job-w"); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(custom)
	names := []string{}
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if len(names) != 1 || names[0] != "VL.AddOn.dll" {
		t.Fatalf("bin\\Custom holds %v, want only VL.AddOn.dll", names)
	}
}

// ── review round 3, P3-4: crash leftovers and repeated rejects ──

func placeFixture(t *testing.T, body string) (docs, custom, src string) {
	t.Helper()
	root := t.TempDir()
	docs = mkNT8(t, root, "alice", true)
	custom = filepath.Join(docs, "bin", "Custom")
	src = filepath.Join(root, "new", "VL.AddOn.dll")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return docs, custom, src
}

// contentsUnder returns every regular file's contents under dir (relative path → body).
func contentsUnder(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr == nil {
			rel, _ := filepath.Rel(dir, p)
			out[rel] = string(b)
		}
		return nil
	})
	return out
}

func hasBody(m map[string]string, body string) bool {
	for _, v := range m {
		if v == body {
			return true
		}
	}
	return false
}

// A crash between the temp copy and the rename leaves .VL.AddOn.<job>.placing in
// bin\Custom. The next place of that job MOVES it into the job's backup dir (never
// deletes it, never writes over it) before it copies again.
func TestPlaceMovesALeftoverTempOfTheJobAside(t *testing.T) {
	docs, custom, src := placeFixture(t, "new dll")
	leftover := filepath.Join(custom, ".VL.AddOn.job-x.placing")
	if err := os.WriteFile(leftover, []byte("partial copy from a crashed place"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, _ := sha256File(src)
	if _, err := Place(Config{DocsDir: docs}, src, sum, "job-x"); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(custom); len(ents) != 1 || ents[0].Name() != "VL.AddOn.dll" {
		names := []string{}
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("bin\\Custom holds %v, want VL.AddOn.dll only", names)
	}
	if !hasBody(contentsUnder(t, filepath.Join(docs, "vl-addon-backups", "job-x")), "partial copy from a crashed place") {
		t.Fatalf("the leftover temp was not kept in the job's backup dir: %v", contentsUnder(t, filepath.Join(docs, "vl-addon-backups")))
	}
}

// Two rejected places in one job keep BOTH rejected files (unique names: the second never
// renames over the first).
func TestPlaceSecondRejectKeepsTheFirst(t *testing.T) {
	docs, _, src := placeFixture(t, "rejected one")
	if _, err := Place(Config{DocsDir: docs}, src, "deadbeef", "job-y"); err == nil {
		t.Fatal("want a sha mismatch")
	}
	if err := os.WriteFile(src+".2", []byte("rejected two"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Place(Config{DocsDir: docs}, src+".2", "deadbeef", "job-y"); err == nil {
		t.Fatal("want a sha mismatch")
	}
	got := contentsUnder(t, filepath.Join(docs, "vl-addon-backups", "job-y"))
	if !hasBody(got, "rejected one") || !hasBody(got, "rejected two") {
		t.Fatalf("the job's backup dir holds %v: want both rejected files", got)
	}
}

// A place of the same job run AGAIN (a crash after its rename, before the job recorded
// the step) must never move a file over the job's backup of the OLD AddOn: when the dll
// in place already is the job's verified build, Place returns the backup it made;
// anything else is refused with every file left where it is.
func TestPlaceNeverMovesAFileOverTheJobsBackup(t *testing.T) {
	docs, custom, src := placeFixture(t, "new dll")
	dest := filepath.Join(custom, "VL.AddOn.dll")
	if err := os.WriteFile(dest, []byte("old dll"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, _ := sha256File(src)
	b1, err := Place(Config{DocsDir: docs}, src, sum, "job-z")
	if err != nil {
		t.Fatal(err)
	}
	b2, err := Place(Config{DocsDir: docs}, src, sum, "job-z") // the re-run
	if err != nil || b2 != b1 {
		t.Fatalf("re-run of a completed place: backup %q err %v, want %q and no error", b2, err, b1)
	}
	if b, _ := os.ReadFile(filepath.Join(b1, "VL.AddOn.dll")); string(b) != "old dll" {
		t.Fatalf("the job's backup holds %q after the re-run, want the old dll", b)
	}
	if b, _ := os.ReadFile(dest); string(b) != "new dll" {
		t.Fatalf("VL.AddOn.dll holds %q, want the new dll", b)
	}
	// someone else's file in place while the job's backup exists: refused, nothing moved
	if err := os.Rename(dest, dest+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("a third dll"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b3, err := Place(Config{DocsDir: docs}, src, sum, "job-z"); err == nil || b3 != "" {
		t.Fatalf("a different dll in place while the job's backup exists: backup %q err %v, want refused with no backup to revert over", b3, err)
	}
	if b, _ := os.ReadFile(filepath.Join(b1, "VL.AddOn.dll")); string(b) != "old dll" {
		t.Fatalf("the job's backup holds %q, want the old dll", b)
	}
	if b, _ := os.ReadFile(dest); string(b) != "a third dll" {
		t.Fatalf("VL.AddOn.dll holds %q, want the third dll left in place", b)
	}
}

// final review P3-4 (mutant M3): a re-run of the job's place after the earlier run moved
// the old DLL out but stopped before the new one was in place (the job's backup present,
// VL.AddOn.dll absent) RETURNS that backup — also when this place then fails — so the
// caller records it and its revert moves the old DLL back.
func TestPlaceReRunAfterTheMoveOutReturnsTheJobBackup(t *testing.T) {
	docs, custom, src := placeFixture(t, "new dll")
	dest := filepath.Join(custom, "VL.AddOn.dll")
	jobBackup := filepath.Join(docs, "vl-addon-backups", "job-m3")
	if err := os.MkdirAll(jobBackup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobBackup, "VL.AddOn.dll"), []byte("old dll"), 0o644); err != nil {
		t.Fatal(err)
	}
	// the re-run's copy fails its check: the backup must still come back with the error
	if b, err := Place(Config{DocsDir: docs}, src, "deadbeef", "job-m3"); err == nil || b != jobBackup {
		t.Fatalf("failed re-run after the move-out: backup %q err %v, want %q with the error", b, err, jobBackup)
	}
	// the re-run's copy verifies: the new dll in place, the job's backup returned and untouched
	sum, _ := sha256File(src)
	b, err := Place(Config{DocsDir: docs}, src, sum, "job-m3")
	if err != nil || b != jobBackup {
		t.Fatalf("re-run after the move-out: backup %q err %v, want %q", b, err, jobBackup)
	}
	if got, _ := os.ReadFile(dest); string(got) != "new dll" {
		t.Fatalf("VL.AddOn.dll holds %q, want the new dll", got)
	}
	if got, _ := os.ReadFile(filepath.Join(jobBackup, "VL.AddOn.dll")); string(got) != "old dll" {
		t.Fatalf("the job's backup holds %q, want the old dll", got)
	}
}
