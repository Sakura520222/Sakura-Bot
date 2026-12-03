// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package breakglass

import (
	"context"
	"database/sql"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type DiagnosticResult struct {
	ChatType        string `json:"chat_type"`
	Enabled         bool   `json:"enabled"`
	ArchiveEnabled  bool   `json:"archive_enabled"`
	ArchiveRevision int64  `json:"archive_revision"`
	GuardMode       string `json:"guard_mode,omitempty"`
	GuardRevision   int64  `json:"guard_revision,omitempty"`
}
type ArchiveResult struct {
	ID        int64  `json:"message_id"`
	Published int64  `json:"published_at"`
	Revision  int64  `json:"revision"`
	Text      string `json:"text"`
}
type Result struct {
	Diagnostic *DiagnosticResult `json:"diagnostic,omitempty"`
	Message    *ArchiveResult    `json:"message,omitempty"`
}

func (s *Store) snapshot(ctx context.Context, tx *sql.Tx, t Ticket, wantBody bool) (Result, int64, error) {
	// Asset UUID, chat type, community, tenant and live binding all come from the
	// stored ticket. No caller-provided field is accepted on the read endpoint.
	var d DiagnosticResult
	err := tx.QueryRowContext(ctx, `SELECT m.chat_type,m.enabled,COALESCE(a.enabled,FALSE),COALESCE(a.revision,0),COALESCE(g.mode,''),COALESCE(g.revision,0)
  FROM managed_chats m JOIN tenants o ON o.id=m.tenant_id AND o.status='active'
  LEFT JOIN private_knowledge_archives a ON a.tenant_id=m.tenant_id AND a.community_id=m.community_id AND a.managed_chat_id=m.id
  LEFT JOIN managed_guard_policies g ON g.tenant_id=m.tenant_id AND g.community_id=m.community_id AND g.managed_chat_id=m.id
  WHERE m.tenant_id=? AND m.community_id=? AND m.id=?`+s.lock(), t.Tenant, t.Community, t.Asset).Scan(&d.ChatType, &d.Enabled, &d.ArchiveEnabled, &d.ArchiveRevision, &d.GuardMode, &d.GuardRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, 0, ErrUnavailable
	}
	if err != nil {
		return Result{}, 0, err
	}
	if t.Kind == Diagnostic {
		return Result{Diagnostic: &d}, 0, nil
	}
	if t.Kind != Message || d.ChatType != "channel" || !d.Enabled || !d.ArchiveEnabled {
		return Result{}, 0, ErrUnavailable
	}
	var m ArchiveResult
	q := `SELECT telegram_message_id,published_at,revision`
	if wantBody {
		q += ",content"
	}
	q += ` FROM private_knowledge_sources WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_message_id=? AND deleted=FALSE AND content<>''`
	args := []any{t.Tenant, t.Community, t.Asset, t.MessageID}
	if wantBody {
		q += " AND revision=?"
		args = append(args, t.ApprovedRevision)
	}
	dest := []any{&m.ID, &m.Published, &m.Revision}
	if wantBody {
		dest = append(dest, &m.Text)
	}
	err = tx.QueryRowContext(ctx, q+s.lock(), args...).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, 0, ErrUnavailable
	}
	if err != nil {
		return Result{}, 0, err
	}
	return Result{Message: &m}, m.Revision, nil
}

// The recorded approving owner must still hold that precise active membership.
func (s *Store) ownerEpoch(ctx context.Context, tx *sql.Tx, tid, uid string) (string, error) {
	var stamp string
	err := tx.QueryRowContext(ctx, `SELECT CAST(m.updated_at AS CHAR) FROM tenant_members m JOIN platform_users u ON u.id=m.user_id AND u.status='active'
 JOIN tenants t ON t.id=m.tenant_id AND t.status='active' WHERE m.tenant_id=? AND m.user_id=? AND m.role='tenant_owner' AND m.status='active'`+s.lock(), tid, uid).Scan(&stamp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrDenied
	}
	return stamp, err
}
func (s *Store) Decide(ctx context.Context, a Actor, id, action, fingerprint string) error {
	if action != "approve" && action != "deny" && action != "revoke" {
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
	t, err := s.ticket(ctx, tx, id)
	if err != nil {
		return err
	}
	refuse := func(code string, cause error) error {
		return s.deny(ctx, tx, &t, a.User, "decision_denied", code, cause)
	}
	if t.Tenant != a.Tenant || l.role != tenant.RoleTenantOwner {
		return refuse("not_source_owner", ErrDenied)
	}
	if a.User == t.Operator {
		return refuse("separation_of_duties", ErrDenied)
	}
	next := "denied"
	epoch := ""
	revision := int64(0)
	if action == "revoke" {
		if t.State == "revoked" {
			return nil
		}
		if t.State != "approved" && t.State != "pending" {
			return refuse("not_active", ErrState)
		}
		next = "revoked"
	} else {
		if t.Expires <= s.now().UnixMilli() {
			return refuse("expired", ErrExpired)
		}
		if t.State != "pending" {
			return refuse("not_pending", ErrState)
		}
		if action == "approve" {
			if fingerprint != t.scopeHash {
				return refuse("scope_unconfirmed", ErrState)
			}
			current, e := s.operatorEpoch(ctx, tx, t.Operator, true, true)
			if errors.Is(e, ErrDenied) || e == nil && current != t.epoch {
				return refuse("operator_changed", ErrDenied)
			}
			if e != nil {
				return e
			}
			epoch, err = s.ownerEpoch(ctx, tx, t.Tenant, a.User)
			if err != nil {
				return err
			}
			_, revision, err = s.snapshot(ctx, tx, t, false)
			if errors.Is(err, ErrUnavailable) {
				return refuse("resource_changed", ErrUnavailable)
			}
			if err != nil {
				return err
			}
			next = "approved"
			t.ApprovedBy = a.User
			t.ApprovedRevision = revision
		}
	}
	t.Decided = s.now().UnixMilli()
	t.State = next
	if next == "approved" {
		_, err = tx.ExecContext(ctx, `UPDATE break_glass_decisions SET state=?,approved_by=?,owner_epoch=?,resource_revision=?,decided_at=? WHERE tenant_id=? AND ticket_id=?`, next, a.User, epoch, revision, t.Decided, t.Tenant, t.ID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE break_glass_decisions SET state=?,decided_at=? WHERE tenant_id=? AND ticket_id=?`, next, t.Decided, t.Tenant, t.ID)
	}
	if err != nil {
		return err
	}
	if err = s.append(ctx, tx, &t, a.User, "decision", next); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) Read(ctx context.Context, a Actor, id string, scopeOverride bool) (Result, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer tx.Rollback()
	_, err = s.login(ctx, tx, a, true)
	if err != nil {
		return Result{}, err
	}
	t, err := s.ticket(ctx, tx, id)
	if err != nil {
		return Result{}, err
	}
	refuse := func(code string, cause error) (Result, error) {
		return Result{}, s.deny(ctx, tx, &t, a.User, "read_denied", code, cause)
	}
	if a.User != t.Operator {
		// Only a current support operator may record a denial on someone else's ticket.
		if _, err := s.operatorEpoch(ctx, tx, a.User, a.OwnerVerified, true); err != nil {
			return Result{}, err
		}
		return refuse("not_assigned", ErrDenied)
	}
	if scopeOverride {
		return refuse("scope_override", ErrInvalid)
	}
	epoch, err := s.operatorEpoch(ctx, tx, a.User, a.OwnerVerified, true)
	if errors.Is(err, ErrDenied) || err == nil && epoch != t.epoch {
		return refuse("operator_changed", ErrDenied)
	}
	if err != nil {
		return Result{}, err
	}
	if t.State != "approved" {
		return refuse("not_approved", ErrDenied)
	}
	var lastDecision, by string
	var recordedRevision int64
	err = tx.QueryRowContext(ctx, `SELECT result_code,actor_ref,approved_revision FROM break_glass_audit WHERE chain_id=? AND event_name='decision' ORDER BY ordinal DESC LIMIT 1`, t.chain).Scan(&lastDecision, &by, &recordedRevision)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (lastDecision != "approved" || by != digest(t.salt, "actor-v1", t.ApprovedBy) || recordedRevision != t.ApprovedRevision) {
		return Result{}, ErrAudit
	}
	if err != nil {
		return Result{}, err
	}
	if t.Expires <= s.now().UnixMilli() {
		return refuse("expired", ErrExpired)
	}
	owner, err := s.ownerEpoch(ctx, tx, t.Tenant, t.ApprovedBy)
	if errors.Is(err, ErrDenied) || err == nil && t.ownerEpoch != owner {
		return refuse("owner_changed", ErrDenied)
	}
	if err != nil {
		return Result{}, err
	}
	result, _, err := s.snapshot(ctx, tx, t, true)
	if errors.Is(err, ErrUnavailable) {
		return refuse("resource_changed", ErrUnavailable)
	}
	if err != nil {
		return Result{}, err
	}
	if t.Expires <= s.now().UnixMilli() {
		return refuse("expired", ErrExpired)
	}
	// Never hand a body to HTTP before its audit event and head have committed.
	if err = s.append(ctx, tx, &t, a.User, "read", t.Kind); err != nil {
		return Result{}, err
	}
	if err = tx.Commit(); err != nil {
		return Result{}, err
	}
	return result, nil
}
