// Package release1schema is RELEASE 1's job-file reader, frozen, for tests only:
// the struct shapes of c6f9c0663 (v2026.11.25.1, LIVE on the box) copied
// mechanically by gen.go into schema.go, and Check, which reads a job file the
// way that release's updaterjob.decode does — one JSON object, unknown keys
// REFUSED at every depth, nothing after it, and byte-identical to what that
// release's writer (json.MarshalIndent, two spaces, trailing newline) would
// write for it.
//
// Why it exists (fix/addon-builder-nt8-819-1125 review P1-A): a job file is read
// by the updater AND the bot of whatever release is installed. After a rollback to
// Release 1, a job file this branch wrote that Release 1 cannot decode makes its
// start sweep fail (a NON-terminal job: vl-updater serve exits, Updates are dead)
// or its GET /api/updates/jobs/:id 404. So nothing this branch writes into a job
// file may carry a key Release 1 does not know. Evidence (map[string]string) is
// free-form in Release 1 too: new evidence keys are fine.
//
// Check covers the schema and the canonical form; Release 1's Validate (the state
// table walk) is the same code as this branch's (internal/updaterjob/states.go
// and the Validate in job.go are unchanged since c6f9c0663), and the gate also
// runs c6f9c0663's real Read/ListTolerant over every job file the tests write.
package release1schema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// Check reports why Release 1's reader would refuse job file b (nil = it reads).
func Check(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var j R1Job
	if err := dec.Decode(&j); err != nil {
		return fmt.Errorf("release 1 reader: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("release 1 reader: data after the job object")
	}
	again, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return fmt.Errorf("release 1 reader: re-encode: %w", err)
	}
	if again = append(again, '\n'); !bytes.Equal(again, b) {
		return fmt.Errorf("release 1 reader: not Release 1's canonical form (a key it drops, reorders or renders differently)")
	}
	return nil
}
