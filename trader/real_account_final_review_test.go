package trader

// Final review P3 folds (release/combined-1130, 2026-11-29).
//
// P3-5: the CME-calendar refusal of a real entry is BY DESIGN (a real account
// on a date that is not "normal", or inside the last 30 min before an early
// close) — not an incident. It must not page the owner as a P0 every distinct
// reason: it is logged, and at most ONE P2 notice (alert row + push) is raised
// per account per CT day.
//
// P3-8: the boot-recover exits-only seed (store unreadable + NT8 shows the
// bound real account holding) is DROPPED when the read-back finds no active
// row for that account and NT8 proves the account flat with no working orders
// (fresh positions frame AND fresh order book). Unproven flat keeps the seed:
// exits are never blocked.

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
	"time"

	ntwire "vl/provider/ninjatrader"
	"vl/store"
)

func TestRealCalendarRefusalNoticeIsOneP2PerCTDay(t *testing.T) {
	at, st := resetTrader(t, store.StrategyConfig{}) // no day plan: the row must still be written (ops kind)
	loc := chicagoLoc()
	d1a := time.Date(2026, 11, 27, 8, 30, 0, 0, loc)
	d1b := time.Date(2026, 11, 27, 11, 50, 0, 0, loc) // a different reason (last 30 min) the same CT day
	d2 := time.Date(2026, 12, 24, 9, 0, 0, 0, loc)
	at.realCalendarRefusalNotice("LTE1", "OpenWithBracket", "trading date 2026-11-27 is not a normal CME session (Day after Thanksgiving: SHORTENED, closes 12:15 CT)", d1a)
	at.realCalendarRefusalNotice("LTE1", "OpenWithBracket", "trading date 2026-11-27 is not a normal CME session (Day after Thanksgiving: SHORTENED, closes 12:15 CT)", d1a.Add(5*time.Minute))
	at.realCalendarRefusalNotice("LTE1", "PlaceLimitEntry", "CME early close at 12:15 CT (Day after Thanksgiving, trading date 2026-11-27) — no new real-account entries in the last 30 min before an early close", d1b)
	rows, err := st.Alert().List(at.id, 50)
	if err != nil {
		t.Fatal(err)
	}
	count := func() (p2, p0 int) {
		rows, _ = st.Alert().List(at.id, 50)
		for _, r := range rows {
			if r.Kind == alertKindRealCalendar && r.Level == "P2" {
				p2++
			}
			if r.Level == "P0" {
				p0++
			}
		}
		return
	}
	if p2, p0 := count(); p2 != 1 || p0 != 0 {
		t.Fatalf("one CT day of calendar refusals = ONE P2 row and no P0, got p2=%d p0=%d rows=%+v", p2, p0, rows)
	}
	at.realCalendarRefusalNotice("LTE1", "OpenWithBracket", "trading date 2026-12-24 is not a normal CME session (Christmas Eve: SHORTENED, closes 12:15 CT)", d2)
	if p2, p0 := count(); p2 != 2 || p0 != 0 {
		t.Fatalf("a new CT day may raise one more P2, never a P0: p2=%d p0=%d", p2, p0)
	}
	if !ownerPushKind("P2", alertKindRealCalendar) || ownerPushKind("P0", alertKindRealCalendar) {
		t.Fatal("the calendar notice is pushed at P2 only (an info push, at most one per CT day)")
	}
	if !isOpsAlertKind(alertKindRealCalendar) {
		t.Fatal("the calendar notice is an ops kind (written for a trader with no day plan)")
	}
}

// wireRealAccount installs the calendar notice beside the P0 refusal sink, and
// the calendar notice — not the P0 sink — is what it calls.
func TestWireRealAccountInstallsTheCalendarNotice(t *testing.T) {
	fs := token.NewFileSet()
	src, err := os.ReadFile("real_account_wiring.go")
	if err != nil {
		t.Fatal(err)
	}
	f, err := parser.ParseFile(fs, "real_account_wiring.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var body string
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "wireRealAccount" {
			body = string(src[fs.Position(fd.Body.Pos()).Offset:fs.Position(fd.Body.End()).Offset])
		}
	}
	i := strings.Index(body, "nt.SetRealCalendarRefusalSink(")
	if i < 0 {
		t.Fatal("wireRealAccount must install nt.SetRealCalendarRefusalSink")
	}
	if !strings.Contains(body[i:], "at.realCalendarRefusalNotice(") {
		t.Fatal("the calendar sink must call at.realCalendarRefusalNotice (log + one P2 per CT day)")
	}
}

func TestRealAccountBootRecoverDropsTheSeedWhenTheReadBackFindsNoRowAndNT8IsFlat(t *testing.T) {
	t.Setenv("VL_REAL_ACCOUNTS", "on")
	holding := []ntwire.OpenPosition{{Symbol: "MNQ", Side: "long", Quantity: 1}}
	run := func(atReadBack func(srv *ntwire.TCPServer), row *store.RealAccountAuth) (*ntwire.TCPServer, bool) {
		srv := ntwire.NewTCPServer(nil)
		srv.SetAccountsList([]ntwire.AccountInfo{{Name: "LTE1", IsSim: false}}, "")
		srv.SeedPositionsForTestAt("LTE1", holding, time.Now())
		n := 0
		get := func() (*store.RealAccountAuth, error) {
			n++
			if n < 3 {
				return nil, errors.New("database is locked")
			}
			atReadBack(srv)
			return row, nil
		}
		realAccountBootRecover(srv, "t1", "LTE1", get, 5, time.Millisecond, func(string, ...any) {}, func(string, string) {})
		_, kept := srv.RealAccountAuthFor("LTE1")
		return srv, kept
	}
	flatWithEmptyBook := func(srv *ntwire.TCPServer) {
		now := time.Now()
		srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, now)
		srv.OrderSnapshots().PutAt(ntwire.OrderSnapshotPayload{Account: "LTE1", Orders: []ntwire.NT8Order{}}, now)
	}
	if _, kept := run(flatWithEmptyBook, nil); kept {
		t.Fatal("no active row at the read-back and NT8 flat with an empty book: the exits-only seed must be dropped")
	}
	other := &store.RealAccountAuth{TraderID: "t1", Account: "LTE9", State: store.RealAccountConfirmed}
	if _, kept := run(flatWithEmptyBook, other); kept {
		t.Fatal("a row for ANOTHER account is not an active row for this one: the seed must be dropped when flat")
	}
	if _, kept := run(func(*ntwire.TCPServer) {}, nil); !kept {
		t.Fatal("still holding at the read-back: the exits-only seed is kept (exits are never blocked)")
	}
	flatNoBook := func(srv *ntwire.TCPServer) {
		srv.SeedPositionsForTestAt("LTE1", []ntwire.OpenPosition{}, time.Now())
	}
	if _, kept := run(flatNoBook, nil); !kept {
		t.Fatal("flat positions but no order book: flat with no working orders is unproven, the seed is kept")
	}
	// The seed only ever holds exits: a kept seed has entries off.
	srv, kept := run(func(*ntwire.TCPServer) {}, nil)
	if e, _ := srv.RealAccountAuthFor("LTE1"); !kept || e.Entries {
		t.Fatalf("a kept seed is exits-only, got %+v", e)
	}
}
