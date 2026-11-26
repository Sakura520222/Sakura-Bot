// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package breakglass

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"strings"
	"unicode/utf8"
)

type Seat struct {
	Username string `json:"username"`
	Active   bool   `json:"active"`
	Updated  int64  `json:"updated_at"`
}

func (s *Store) Seats(ctx context.Context, a Actor) ([]Seat, error) {
	l, err := s.login(ctx, s.db, a, false)
	if err != nil {
		return nil, err
	}
	if !l.owner {
		return nil, ErrDenied
	}
	rows, err := s.db.QueryContext(ctx, `SELECT u.username,o.active,o.updated_at FROM break_glass_operators o JOIN platform_users u ON u.id=o.user_id ORDER BY o.updated_at DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Seat{}
	for rows.Next() {
		var v Seat
		if err := rows.Scan(&v.Username, &v.Active, &v.Updated); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Assign grants only the ability to request scoped support tickets.
func (s *Store) Assign(ctx context.Context, a Actor, raw string, enabled bool) error {
	name := strings.ToLower(strings.TrimSpace(raw))
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	l, err := s.login(ctx, tx, a, true)
	if err != nil {
		return err
	}
	if !l.owner {
		return ErrDenied
	}
	var uid string
	var platformOwner bool
	err = tx.QueryRowContext(ctx, "SELECT id,is_platform_owner FROM platform_users WHERE username=? AND status='active'"+s.lock(), name).Scan(&uid, &platformOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnavailable
	}
	if err != nil {
		return err
	}
	if platformOwner || uid == a.User {
		return ErrInvalid
	}
	var active bool
	var chain, salt, head string
	var count int64
	err = tx.QueryRowContext(ctx, "SELECT active,chain_id,audit_salt,head_hash,event_count FROM break_glass_operators WHERE user_id=?"+s.lock(), uid).Scan(&active, &chain, &salt, &head, &count)
	exists := err == nil
	if !exists && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if active == enabled {
		return nil
	}
	at := s.now().UnixMilli()
	epoch := database.NewUUIDv7Hex()
	if !exists {
		var seed [32]byte
		if _, err = rand.Read(seed[:]); err != nil {
			return err
		}
		salt = hex.EncodeToString(seed[:])
		chain = database.NewUUIDv7Hex()
		_, err = tx.ExecContext(ctx, `INSERT INTO break_glass_operators(user_id,active,epoch,assigned_by,updated_at,chain_id,audit_salt) VALUES(?,?,?,?,?,?,?)`, uid, enabled, epoch, a.User, at, chain, salt)
		if err != nil {
			return err
		}
	}
	code := "disabled"
	if enabled {
		code = "enabled"
	}
	actor := digest(salt, "actor-v1", a.User)
	scope := digest(salt, "operator-seat-v1", uid)
	next := count + 1
	hash := digest(salt, "event-v1", chain, next, at, "operator_seat", code, int64(0), actor, scope, head)
	_, err = tx.ExecContext(ctx, `INSERT INTO break_glass_audit(chain_id,ordinal,at_ms,event_name,result_code,approved_revision,actor_ref,scope_hash,prev_hash,event_hash) VALUES(?,?,?,'operator_seat',?,0,?,?,?,?)`, chain, next, at, code, actor, scope, head, hash)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE break_glass_operators SET active=?,epoch=?,assigned_by=?,updated_at=?,head_hash=?,event_count=? WHERE user_id=?`, enabled, epoch, a.User, at, hash, next, uid)
	if err != nil {
		return err
	}
	return tx.Commit()
}
