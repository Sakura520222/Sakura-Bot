package db

import (
	"context"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/qaaccount"
)

// Initialize both schema generations before either a standalone or SaaS QA
// process starts serving. Historical data is copied outside startup.
func (m *Manager) InitReservations(ctx context.Context) error {
	if e := m.initLegacyReservations(ctx); e != nil {
		return e
	}
	return qaaccount.Initialize(ctx, m.DB)
}
func (m *Manager) initLegacyReservations(ctx context.Context) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS qa_message_reservations (
 id VARCHAR(100) PRIMARY KEY, user_id BIGINT NOT NULL, query_date DATE NOT NULL,
 source VARCHAR(16) NOT NULL, state VARCHAR(16) NOT NULL, units INT NOT NULL DEFAULT 0, turn_id VARCHAR(100) NOT NULL DEFAULT '',
 created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
 INDEX(state)) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS qa_points(user_id BIGINT PRIMARY KEY, units BIGINT NOT NULL DEFAULT 0) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS qa_checkins(user_id BIGINT NOT NULL,billing_day DATE NOT NULL,units INT NOT NULL,PRIMARY KEY(user_id,billing_day)) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS qa_points_ledger(id VARCHAR(120) PRIMARY KEY,user_id BIGINT NOT NULL,units BIGINT NOT NULL,reason VARCHAR(32) NOT NULL,created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP) ENGINE=InnoDB`,
		`CREATE TABLE IF NOT EXISTS qa_daily_total(billing_day DATE PRIMARY KEY, messages BIGINT NOT NULL DEFAULT 0) ENGINE=InnoDB`,
	} {
		if _, err := m.DB.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// HoldAssistantLease prevents a second runtime from recovering a live process's reservations.
func (m *Manager) HoldAssistantLease(ctx context.Context, stop context.CancelFunc) (func(), error) {
	return m.holdQARuntime(ctx, stop, true)
}
