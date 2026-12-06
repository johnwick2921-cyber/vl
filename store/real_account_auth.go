// Real NT8 account per trader (owner order 2026-11-29, "i want selection on
// real account") — the owner's explicit, typed confirmation that ONE trader may
// trade ONE named non-SIM account.
//
// One row per trader (trader_id is the key). The state is the whole story:
//
//	confirmed   the owner typed the account name; entries AND exits allowed
//	            (entries still need VL_REAL_ACCOUNTS=on and every gate in
//	            trader/ninjatrader/real_account_gate.go)
//	exits_only  entries stopped ("Stop real entries", or a rebind to SIM while
//	            the account was not flat); exits keep working until flat
//	done        the trader no longer has a real account (row kept for history)
//
// The migration is additive (one new table, CREATE IF NOT EXISTS via
// AutoMigrate), exactly like trade_alert_settings: an OLDER binary never names
// this table, so it starts on a DB that has it. Nothing is ever deleted — a
// clear is an UPDATE to state=done (THE ONE RULE).
package store

import (
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Real account states.
const (
	RealAccountConfirmed = "confirmed"
	RealAccountExitsOnly = "exits_only"
	RealAccountDone      = "done"
)

// RealAccountAuth is one trader's real-account authorisation row.
type RealAccountAuth struct {
	TraderID      string `gorm:"column:trader_id;primaryKey" json:"trader_id"`
	Account       string `gorm:"column:account;not null;default:''" json:"account"`
	State         string `gorm:"column:state;not null;default:'done'" json:"state"`
	TypedName     string `gorm:"column:typed_name;not null;default:''" json:"typed_name"`
	ConfirmedAtMs int64  `gorm:"column:confirmed_at_ms;not null;default:0" json:"confirmed_at_ms"`
	UpdatedAtMs   int64  `gorm:"column:updated_at_ms;not null;default:0" json:"updated_at_ms"`
}

func (RealAccountAuth) TableName() string { return "real_account_auth" }

// Active reports a row that still holds the account (entries or exits).
func (r RealAccountAuth) Active() bool {
	return r.State == RealAccountConfirmed || r.State == RealAccountExitsOnly
}

// RealAccountAuthStore wraps the gorm handle.
type RealAccountAuthStore struct{ db *gorm.DB }

func NewRealAccountAuthStore(db *gorm.DB) *RealAccountAuthStore {
	return &RealAccountAuthStore{db: db}
}

// Migrate creates the table when it does not exist (additive only).
func (s *RealAccountAuthStore) Migrate() error {
	return s.db.AutoMigrate(&RealAccountAuth{})
}

// Get returns the trader's row, or nil when the trader never had one.
func (s *RealAccountAuthStore) Get(traderID string) (*RealAccountAuth, error) {
	id := strings.TrimSpace(traderID)
	if s == nil || s.db == nil || id == "" {
		return nil, nil
	}
	var r RealAccountAuth
	err := s.db.Where("trader_id = ?", id).First(&r).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Confirm records the owner's typed confirmation (UPSERT, WHERE-scoped by the
// primary key). typed must equal account exactly — the store refuses anything
// else so no caller can write a confirmation the owner did not type.
func (s *RealAccountAuthStore) Confirm(traderID, account, typed string) error {
	id := strings.TrimSpace(traderID)
	if id == "" || account == "" {
		return fmt.Errorf("real_account_auth: trader id and account are required")
	}
	if typed != account {
		return fmt.Errorf("real_account_auth: typed name %q does not match account %q", typed, account)
	}
	now := time.Now().UnixMilli()
	return s.db.Exec(
		`INSERT INTO real_account_auth (trader_id, account, state, typed_name, confirmed_at_ms, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(trader_id) DO UPDATE SET
		   account = excluded.account,
		   state = excluded.state,
		   typed_name = excluded.typed_name,
		   confirmed_at_ms = excluded.confirmed_at_ms,
		   updated_at_ms = excluded.updated_at_ms`,
		id, account, RealAccountConfirmed, typed, now, now,
	).Error
}

// SetState moves an existing row to exits_only or done (an UPDATE, never a
// delete). A trader with no row is a no-op.
func (s *RealAccountAuthStore) SetState(traderID, state string) error {
	id := strings.TrimSpace(traderID)
	if id == "" {
		return nil
	}
	switch state {
	case RealAccountExitsOnly, RealAccountDone:
	default:
		return fmt.Errorf("real_account_auth: SetState only moves to %s or %s, not %q", RealAccountExitsOnly, RealAccountDone, state)
	}
	return s.db.Model(&RealAccountAuth{}).Where("trader_id = ?", id).
		Updates(map[string]interface{}{"state": state, "updated_at_ms": time.Now().UnixMilli()}).Error
}

// ActiveRows returns every row that still holds an account (confirmed or
// exits_only), ordered by trader id — the boot line and the one-account rule.
func (s *RealAccountAuthStore) ActiveRows() ([]RealAccountAuth, error) {
	var rows []RealAccountAuth
	if s == nil || s.db == nil {
		return nil, nil
	}
	err := s.db.Where("state IN ?", []string{RealAccountConfirmed, RealAccountExitsOnly}).
		Order("trader_id ASC").Find(&rows).Error
	return rows, err
}
