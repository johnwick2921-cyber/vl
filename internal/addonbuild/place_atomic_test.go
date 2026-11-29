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
