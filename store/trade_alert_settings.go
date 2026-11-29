// Trade alerts (owner order 2026-11-28, "why in and out not notify on telegram
// position") — the per-trader switch for the Telegram message the owner gets
// when a position opens, grows, shrinks or closes (internal/tradealert).
//
// DEFAULT ON. A trader with NO row here is ON: the table only ever records the
// owner's explicit choice, so a new trader, and every trader that existed before
// this table, is announced without any write. The migration is additive (one new
// table, CREATE IF NOT EXISTS via AutoMigrate); no existing row of any table is
// touched, and nothing is ever deleted — turning a trader back ON writes
// enabled=1 over its row, it does not remove it (THE ONE RULE).
package store

import (
	"strings"
	"time"

	"gorm.io/gorm"
)

// TradeAlertSetting is the owner's explicit trade-alert choice for one trader.
type TradeAlertSetting struct {
	TraderID    string `gorm:"column:trader_id;primaryKey" json:"trader_id"`
	Enabled     bool   `gorm:"column:enabled;not null;default:true" json:"enabled"`
	UpdatedAtMs int64  `gorm:"column:updated_at_ms;not null;default:0" json:"updated_at_ms"`
}

func (TradeAlertSetting) TableName() string { return "trade_alert_settings" }

// TradeAlertSettingStore wraps the gorm handle.
type TradeAlertSettingStore struct{ db *gorm.DB }

func NewTradeAlertSettingStore(db *gorm.DB) *TradeAlertSettingStore {
	return &TradeAlertSettingStore{db: db}
}

// Migrate creates the table when it does not exist (additive only).
func (s *TradeAlertSettingStore) Migrate() error {
	return s.db.AutoMigrate(&TradeAlertSetting{})
}

// Enabled reports the trader's trade-alert switch. No row = ON (the default).
// A read error is returned with ok=true-by-default left to the caller: the
// notifier treats an unreadable switch as ON and logs it, because a missed fill
// message is the error the owner ordered fixed.
func (s *TradeAlertSettingStore) Enabled(traderID string) (bool, error) {
	id := strings.TrimSpace(traderID)
	if s == nil || s.db == nil || id == "" {
		return true, nil
	}
	var r TradeAlertSetting
	err := s.db.Where("trader_id = ?", id).First(&r).Error
	if err == gorm.ErrRecordNotFound {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	return r.Enabled, nil
}

// Set records the owner's choice for one trader (UPSERT, WHERE-scoped by the
// primary key). It never deletes: ON after OFF overwrites enabled.
func (s *TradeAlertSettingStore) Set(traderID string, enabled bool) error {
	id := strings.TrimSpace(traderID)
	if id == "" {
		return nil
	}
	return s.db.Exec(
		`INSERT INTO trade_alert_settings (trader_id, enabled, updated_at_ms)
		 VALUES (?, ?, ?)
		 ON CONFLICT(trader_id) DO UPDATE SET
		   enabled = excluded.enabled,
		   updated_at_ms = excluded.updated_at_ms`,
		id, enabled, time.Now().UnixMilli(),
	).Error
}

// Off returns the trader ids the owner turned OFF (for the boot line).
func (s *TradeAlertSettingStore) Off() ([]string, error) {
	var rows []TradeAlertSetting
	if err := s.db.Where("enabled = ?", false).Order("trader_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.TraderID)
	}
	return out, nil
}
