package updaterjob

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"vl/internal/updaterjob/release1schema"
)

// ── fix/addon-builder-nt8-819-1125 review P1-A: Release 1 must read every job file ──
//
// Release 1 (c6f9c0663, LIVE on the box) reads job files with a strict decoder:
// unknown keys refused at every depth, and the bytes must be exactly what its own
// writer would produce. A job file this branch writes with ONE key Release 1 does not
// know is "corrupt" to it: after a rollback to Release 1 a non-terminal such job (say
// recovery_needed) fails its start sweep (vl-updater serve exits 2: Updates dead), and
// its bot's GET /api/updates/jobs/:id 404s the job. release1schema holds Release 1's
// struct shapes, copied mechanically (release1schema/gen.go), and its reader.
//
// These tests write job files through THIS branch's production writer (encode, the
// bytes Write puts on disk) and require Release 1's reader to accept every one. The
// worker-level twin (updaterworker: every job file every rig test leaves behind) is
// TestRelease1ReadsEveryRigJobFile's cleanup check.

// TestRelease1ReadsTheGoldenJobFiles: both goldens (the maximal-key fixture and the
// first file) are read by Release 1.
func TestRelease1ReadsTheGoldenJobFiles(t *testing.T) {
	for _, name := range []string{"job_full.golden.json", "job_requested.golden.json"} {
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := release1schema.Check(b); err != nil {
			t.Errorf("%s: Release 1 cannot read it: %v", name, err)
		}
	}
}

// TestRelease1ReadsAJobWithEveryFieldSet fills EVERY exported field of this branch's
// Job, at every depth (pointers allocated, slices and maps given one element), for
// every state, encodes it with the production writer and has Release 1 read it. A key
// added anywhere in the schema — set by some path or not — fails here, by name.
func TestRelease1ReadsAJobWithEveryFieldSet(t *testing.T) {
	for _, s := range AllStates() {
		var j Job
		fillEvery(reflect.ValueOf(&j).Elem())
		j.State = s
		for i := range j.Transitions {
			j.Transitions[i].State = s
		}
		b, err := encode(j)
		if err != nil {
			t.Fatal(err)
		}
		if err := release1schema.Check(b); err != nil {
			t.Fatalf("state %s: a job with every field set is refused by Release 1: %v\n%s", s, err, b)
		}
	}
}

// TestRelease1KeySetIsThisBranchsKeySet compares the two schemas key by key, at every
// depth, both ways, so the failure names the offending key path (an added key breaks
// Release 1; a dropped key would make this branch lose what Release 1 wrote).
func TestRelease1KeySetIsThisBranchsKeySet(t *testing.T) {
	ours, theirs := map[string]bool{}, map[string]bool{}
	schemaKeyPaths(reflect.TypeOf(Job{}), "", ours)
	schemaKeyPaths(reflect.TypeOf(release1schema.R1Job{}), "", theirs)
	for k := range ours {
		if !theirs[k] {
			t.Errorf("job key %q is not in Release 1's schema: Release 1's strict reader refuses every job file that carries it", k)
		}
	}
	for k := range theirs {
		if !ours[k] {
			t.Errorf("Release 1's job key %q is missing here: a job file Release 1 wrote would not read", k)
		}
	}
}

func fillEvery(v reflect.Value) {
	switch v.Kind() {
	case reflect.Ptr:
		v.Set(reflect.New(v.Type().Elem()))
		fillEvery(v.Elem())
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(time.Time{}) {
			v.Set(reflect.ValueOf(time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC)))
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fillEvery(v.Field(i))
			}
		}
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		fillEvery(s.Index(0))
		v.Set(s)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fillEvery(k)
		fillEvery(e)
		m.SetMapIndex(k, e)
		v.Set(m)
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	}
}

// schemaKeyPaths collects every JSON key path of t ("nt8.placed_sha256"); a map is free-form
// below it (Receipt.Evidence: any key reads in both releases).
func schemaKeyPaths(t reflect.Type, prefix string, out map[string]bool) {
	for t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t == reflect.TypeOf(time.Time{}) {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[prefix+name] = true
		schemaKeyPaths(f.Type, prefix+name+".", out)
	}
}
