// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package breakglass

import (
	"context"
	"database/sql"
	"errors"
)

type Event struct {
	Seq      int64  `json:"seq"`
	At       int64  `json:"at"`
	Event    string `json:"event"`
	Result   string `json:"result"`
	Actor    string `json:"actor"`
	Hash     string `json:"hash"`
	Revision int64  `json:"revision,omitempty"`
}
type History struct {
	Items []Event `json:"items"`
	Total int64   `json:"total"`
	Head  string  `json:"head"`
}

func (s *Store) append(ctx context.Context, tx *sql.Tx, t *Ticket, actor, event, result string) error {
	var tail string
	var last int64
	err := tx.QueryRowContext(ctx, `SELECT ordinal,event_hash FROM break_glass_audit WHERE chain_id=? ORDER BY ordinal DESC LIMIT 1`, t.chain).Scan(&last, &tail)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if tail != t.head || last != t.count {
		return ErrAudit
	}
	next, at := t.count+1, s.now().UnixMilli()
	who := digest(t.salt, "actor-v1", actor)
	hash := digest(t.salt, "event-v1", t.chain, next, at, event, result, t.ApprovedRevision, who, t.scopeHash, t.head)
	_, err = tx.ExecContext(ctx, `INSERT INTO break_glass_audit(chain_id,ordinal,at_ms,event_name,result_code,approved_revision,actor_ref,scope_hash,prev_hash,event_hash) VALUES(?,?,?,?,?,?,?,?,?,?)`, t.chain, next, at, event, result, t.ApprovedRevision, who, t.scopeHash, t.head, hash)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE break_glass_decisions SET event_count=?,head_hash=? WHERE tenant_id=? AND ticket_id=? AND event_count=? AND head_hash=?`, next, hash, t.Tenant, t.ID, t.count, t.head)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrAudit
	}
	t.count, t.head = next, hash
	return nil
}

// deny commits the audit event even though the protected operation failed.
func (s *Store) deny(ctx context.Context, tx *sql.Tx, t *Ticket, actor, event, code string, cause error) error {
	if err := s.append(ctx, tx, t, actor, event, code); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return cause
}
func (s *Store) History(ctx context.Context, a Actor, id string, owner bool) (History, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return History{}, err
	}
	defer tx.Rollback()
	l, err := s.login(ctx, tx, a, true)
	if err != nil {
		return History{}, err
	}
	t, err := s.ticket(ctx, tx, id)
	if err != nil {
		return History{}, err
	}
	if owner {
		if a.Tenant != t.Tenant || l.role != "tenant_owner" {
			return History{}, ErrDenied
		}
	} else {
		if a.User != t.Operator {
			return History{}, ErrDenied
		}
		if _, err = s.operatorEpoch(ctx, tx, a.User, a.OwnerVerified, true); err != nil {
			return History{}, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT ordinal,at_ms,event_name,result_code,approved_revision,actor_ref,scope_hash,prev_hash,event_hash FROM break_glass_audit WHERE chain_id=? ORDER BY ordinal`, t.chain)
	if err != nil {
		return History{}, err
	}
	out := History{Items: []Event{}}
	previous := ""
	for rows.Next() {
		var e Event
		var actor, scope, prev string
		if err = rows.Scan(&e.Seq, &e.At, &e.Event, &e.Result, &e.Revision, &actor, &scope, &prev, &e.Hash); err != nil {
			break
		}
		if e.Seq != out.Total+1 || prev != previous || scope != t.scopeHash || e.Hash != digest(t.salt, "event-v1", t.chain, e.Seq, e.At, e.Event, e.Result, e.Revision, actor, scope, prev) {
			err = ErrAudit
			break
		}
		e.Actor = actor[:min(len(actor), 12)]
		if actor == digest(t.salt, "actor-v1", t.Operator) {
			e.Actor = "operator"
		} else if t.ApprovedBy != "" && actor == digest(t.salt, "actor-v1", t.ApprovedBy) {
			e.Actor = "owner"
		}
		out.Total = e.Seq
		previous = e.Hash
		if e.Seq > t.count-100 {
			out.Items = append(out.Items, e)
		}
	}
	rows.Close()
	if err != nil {
		return History{}, err
	}
	if err = rows.Err(); err != nil {
		return History{}, err
	}
	if out.Total != t.count || previous != t.head {
		return History{}, ErrAudit
	}
	out.Head = previous
	return out, tx.Commit()
}
