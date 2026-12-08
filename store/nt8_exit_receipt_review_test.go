package store

import (
	"strings"
	"testing"
)

// R-M2 (P2-D review round, 2026-12-08) — receipts that OVER-count the exited
// contracts are not a receipt-truth total: the leg sum stands and the note
// says WHICH count disagreed (never "no receipt"). The `qty < exited` mutant
// survived before this pin.
func TestApplyNT8ExitOverCountedReceiptsFallBackAndSaySo(t *testing.T) {
	st := p2dStore(t, "p2d-over.db")
	row := p2dRow1923(t, st, true)
	// A stray APPLIED receipt already attributed to this row for 4 contracts
	// (more than will have exited after the next 3).
	stray := p2dLeg(row, "stray", "tp", 4, 26790.5, row.EntryTime+1000)
	stray.Applied, stray.PositionID = true, row.ID
	if err := st.GormDB().Create(&stray).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.Position().ApplyNT8Exit(p2dLeg(row, "r1", "tp", 3, 26790.5, row.EntryTime+60_000)); err != nil {
		t.Fatal(err)
	}
	got := p2dGet(t, st, row.ID)
	if strings.Contains(got.PnlCorrectionNote, "entry fill") {
		t.Fatalf("receipts over-count the exited contracts: the total must NOT be a receipt total, note %q", got.PnlCorrectionNote)
	}
	if !strings.Contains(got.PnlCorrectionNote, "receipts cover 7") || !strings.Contains(got.PnlCorrectionNote, "3 exited") {
		t.Fatalf("the fallback note must name both counts (receipts cover 7, 3 exited), got %q", got.PnlCorrectionNote)
	}
}
