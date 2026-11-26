// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package sharedcache

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"sync"
	"time"
)

type Gate interface {
	Allow(context.Context, string, string, int, time.Duration) (bool, error)
}
type sqlGate struct {
	db          *sql.DB
	mu          sync.Mutex
	lastCleanup time.Time
}

func RateGate(redis *Store, db *sql.DB, distributed bool) Gate {
	if redis != nil {
		return redis
	}
	if distributed && db != nil {
		return &sqlGate{db: db}
	}
	return nil
}
func (g *sqlGate) Allow(ctx context.Context, group, subject string, limit int, window time.Duration) (bool, error) {
	now := time.Now()
	ms := now.UnixMilli()
	digest := sha256.Sum256([]byte(subject))
	g.mu.Lock()
	clean := now.Sub(g.lastCleanup) >= time.Minute
	if clean {
		g.lastCleanup = now
	}
	g.mu.Unlock()
	if clean {
		_, _ = g.db.ExecContext(ctx, `DELETE FROM public_rate_windows WHERE expires_at<? LIMIT 1000`, ms)
	}
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO public_rate_windows (group_key,subject_hash,calls,expires_at) VALUES(?,?,1,?)
 ON DUPLICATE KEY UPDATE calls=IF(expires_at<=?,1,LEAST(calls+1,?)),expires_at=IF(expires_at<=?, ?, expires_at)`,
		group, digest[:16], ms+window.Milliseconds(), ms, limit+1, ms, ms+window.Milliseconds())
	if err != nil {
		return false, err
	}
	var n int
	if err = tx.QueryRowContext(ctx, `SELECT calls FROM public_rate_windows WHERE group_key=? AND subject_hash=?`, group, digest[:16]).Scan(&n); err != nil {
		return false, err
	}
	return n <= limit, tx.Commit()
}
