// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package automation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/integrations"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
)

type head struct {
	tenant, community, asset string
	seq                      int64
	run, actor               string
	step                     int
	external                 bool
}

const externalApprovalRecheck = 30 * time.Second

func (s *Store) Run(ctx context.Context, log *slog.Logger) {
	var workers sync.WaitGroup
	workers.Go(func() { s.archiveWorker(ctx, log) })
	consumers := 1
	if s.dialect == database.DialectMySQL {
		consumers = 2
	}
	for range consumers {
		workers.Go(func() { s.consume(ctx, log) })
	}
	defer workers.Wait()
	schedule := time.NewTicker(time.Second)
	defer schedule.Stop()
	for ctx.Err() == nil {
		if _, err := s.TickSchedule(ctx); err != nil && ctx.Err() == nil {
			log.WarnContext(ctx, "定时工作流调度失败", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-schedule.C:
		}
	}
}

func (s *Store) consume(ctx context.Context, log *slog.Logger) {
	for ctx.Err() == nil {
		worked, err := s.processOne(ctx, log)
		if worked && err == nil {
			continue
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Store) ProcessOne(ctx context.Context) (bool, error) {
	return s.processOne(ctx, nil)
}

func (s *Store) processOne(ctx context.Context, log *slog.Logger) (worked bool, err error) {
	var h head
	defer func() {
		if log == nil || err == nil || ctx.Err() != nil {
			return
		}
		trace := h.run
		if trace == "" && h.tenant != "" {
			trace = logging.QueueTraceID("workflow-head", h.tenant, h.asset, strconv.FormatInt(h.seq, 10))
		}
		ctx = logging.WithOperation(ctx, trace, "")
		ctx = logging.WithSubject(ctx, h.tenant, h.community, h.actor)
		log.WarnContext(ctx, "自动化工作流稍后重试", "error", err)
	}()
	var options *sql.TxOptions
	if s.dialect == database.DialectMySQL {
		// Lock the chosen partition, and read current authorization on each query.
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	tx, err := s.db.Raw().BeginTx(ctx, options)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if s.dialect == database.DialectMySQL {
		err = s.claimMySQLHead(ctx, tx, &h)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT tenant_id,community_id,asset_id,head_seq FROM event_partition_locks p
			WHERE head_seq<=tail_seq AND due_at>0 AND due_at<=? AND EXISTS (SELECT 1 FROM tenants t WHERE t.id=p.tenant_id AND t.status='active')
			ORDER BY due_at,asset_id LIMIT 1`, s.now().UnixMilli()).Scan(&h.tenant, &h.community, &h.asset, &h.seq)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = s.advance(ctx, tx, &h)
	if err != nil {
		_ = tx.Rollback()
		if h.run != "" && ctx.Err() == nil {
			err = errors.Join(err, s.recordFailure(ctx, h))
		}
		return true, err
	}
	return true, tx.Commit()
}

func (s *Store) claimMySQLHead(ctx context.Context, tx *sql.Tx, h *head) error {
	// A locking range scan can lock rows before a sort applies LIMIT.
	// Discover candidates without locks, then lock only exact partitions.
	const batchSize = 16
	type candidate struct {
		head
		due int64
	}
	var cursor candidate
	now := s.now().UnixMilli()
	for {
		rows, err := tx.QueryContext(ctx, `SELECT p.tenant_id,p.community_id,p.asset_id,p.head_seq,p.due_at
			FROM event_partition_locks p
			WHERE p.head_seq<=p.tail_seq AND p.due_at>0 AND p.due_at<=?
				AND (p.due_at,p.asset_id,p.tenant_id,p.community_id)>(?,?,?,?)
				AND EXISTS (SELECT 1 FROM tenants t WHERE t.id=p.tenant_id AND t.status='active')
			ORDER BY p.due_at,p.asset_id,p.tenant_id,p.community_id LIMIT ?`,
			now, cursor.due, cursor.asset, cursor.tenant, cursor.community, batchSize)
		if err != nil {
			return err
		}
		ready := make([]candidate, 0, batchSize)
		for rows.Next() {
			var row candidate
			if err := rows.Scan(&row.tenant, &row.community, &row.asset, &row.seq, &row.due); err != nil {
				rows.Close()
				return err
			}
			ready = append(ready, row)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, row := range ready {
			var seq int64
			err := tx.QueryRowContext(ctx, `SELECT p.head_seq FROM event_partition_locks p FORCE INDEX (PRIMARY)
				WHERE p.tenant_id=? AND p.community_id=? AND p.asset_id=?
					AND p.head_seq=? AND p.head_seq<=p.tail_seq AND p.due_at=?
					AND EXISTS (SELECT 1 FROM tenants t WHERE t.id=p.tenant_id AND t.status='active')
				FOR UPDATE OF p SKIP LOCKED`, row.tenant, row.community, row.asset, row.seq, row.due).Scan(&seq)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			*h = row.head
			return nil
		}
		if len(ready) < batchSize {
			return sql.ErrNoRows
		}
		cursor = ready[len(ready)-1]
	}
}

func rawRows(tx *sql.Tx) rowFn {
	return func(ctx context.Context, q string, args ...any) (*sql.Row, error) {
		return tx.QueryRowContext(ctx, q, args...), nil
	}
}

func (s *Store) advance(ctx context.Context, tx *sql.Tx, h *head) error {
	var enabled sql.NullBool
	var assetEnabled bool
	var policy, raw []byte
	var actor, branch, approval, kind, sourceKey, title, state string
	var apiKeyID, keyFingerprint sql.NullString
	var msg, revision int64
	var attempts int
	err := tx.QueryRowContext(ctx, `SELECT r.id,r.state,r.step,r.branch,r.approved_by,COALESCE(v.author_id,''),v.definition,latest.definition,w.enabled,e.kind,e.source_key,e.message_id,e.revision,m.title,
		e.api_key_id,e.api_key_fingerprint,m.enabled,r.attempts
		FROM event_outbox e JOIN workflow_runs r ON r.id=e.public_id AND r.tenant_id=e.tenant_id AND r.community_id=e.community_id
		LEFT JOIN workflows w ON w.id=e.workflow_id AND w.tenant_id=e.tenant_id AND w.community_id=e.community_id
		LEFT JOIN workflow_versions v ON v.workflow_id=w.id AND v.tenant_id=w.tenant_id AND v.version=e.version
		LEFT JOIN workflow_versions latest ON latest.workflow_id=w.id AND latest.tenant_id=w.tenant_id AND latest.version=w.version
		JOIN managed_chats m ON m.id=e.asset_id AND m.tenant_id=e.tenant_id AND m.community_id=e.community_id
		WHERE e.tenant_id=? AND e.community_id=? AND e.asset_id=? AND e.seq=?`, h.tenant, h.community, h.asset, h.seq).
		Scan(&h.run, &state, &h.step, &branch, &approval, &actor, &raw, &policy, &enabled, &kind, &sourceKey, &msg, &revision, &title,
			&apiKeyID, &keyFingerprint, &assetEnabled, &attempts)
	if err != nil {
		return err
	}
	h.external = kind == External
	h.actor = actor
	ctx = logging.WithOperation(ctx, h.run, "")
	if !assetEnabled || (enabled.Valid && !enabled.Bool) || state == "cancelled" {
		return s.finish(ctx, tx, *h, "cancelled")
	}
	if state == "failed" {
		return setDue(ctx, tx, *h, 0)
	}
	if !enabled.Valid || len(raw) == 0 || len(policy) == 0 {
		return deadLetter(ctx, tx, *h, attempts, "definition_unavailable", s.now().UnixMilli())
	}
	if kind == Manual || kind == External {
		// Both entry points persist the authenticated actor as the first
		// component of their existing per-actor idempotency key.
		initiator, key, ok := strings.Cut(sourceKey, ".")
		if !ok || len(initiator) != 32 || strings.Trim(initiator, "0123456789abcdef") != "" || !manualKey.MatchString(key) {
			return s.finish(ctx, tx, *h, "cancelled")
		}
		h.actor = initiator
	}
	scope := tenant.Context{TenantID: h.tenant, CommunityID: h.community, ActorID: h.actor}
	ctx = tenant.WithContext(ctx, scope)
	ctx = logging.WithSubject(ctx, h.tenant, h.community, h.actor)
	var def, latest Definition
	if err = json.Unmarshal(raw, &def); err != nil {
		return err
	}
	if err = json.Unmarshal(policy, &latest); err != nil {
		return err
	}
	if err = def.Validate(); err != nil {
		return err
	}
	if kind == External {
		if !apiKeyID.Valid || !keyFingerprint.Valid {
			return s.finish(ctx, tx, *h, "cancelled")
		}
		live, err := integrations.WorkflowKeyCurrent(ctx, rawRows(tx), s.dialect, s.now, scope, apiKeyID.String, keyFingerprint.String)
		if err != nil {
			return err
		}
		if !live {
			return s.finish(ctx, tx, *h, "cancelled")
		}
	}
	ok, err := memberAllowed(ctx, rawRows(tx), h.tenant, h.community, actor, false)
	if err != nil {
		return err
	}
	if !ok {
		return s.finish(ctx, tx, *h, "cancelled")
	}
	if h.actor != actor || kind == External {
		// Keep the author and approval policies separate. An external
		// credential may only be exercised by a live community manager.
		allowed, err := memberAllowed(ctx, rawRows(tx), h.tenant, h.community, h.actor, kind == External)
		if err != nil {
			return err
		}
		if !allowed {
			return s.finish(ctx, tx, *h, "cancelled")
		}
	}
	sample := title
	if businessKind(kind) {
		if latest.Trigger != kind || latest.Asset != h.asset || def.Asset != h.asset {
			return s.finish(ctx, tx, *h, "cancelled")
		}
		var space string
		var proof wikispaces.Evidence
		err = tx.QueryRowContext(ctx, `SELECT x.sample,x.space_id,x.source_message,x.source_revision,x.grant_version,x.source_epoch FROM event_outbox e JOIN workflow_signals x
 ON x.tenant_id=e.tenant_id AND x.community_id=e.community_id AND x.asset_id=e.asset_id AND x.kind=e.kind AND x.source_key=e.source_key
 JOIN managed_chats m ON m.tenant_id=x.tenant_id AND m.community_id=x.community_id AND m.id=x.asset_id AND m.enabled=TRUE
 WHERE e.tenant_id=? AND e.community_id=? AND e.asset_id=? AND e.seq=?`, h.tenant, h.community, h.asset, h.seq).Scan(&sample, &space, &proof.MessageID, &proof.Revision, &proof.GrantVersion, &proof.SourceEpoch)
		if errors.Is(err, sql.ErrNoRows) {
			return s.finish(ctx, tx, *h, "cancelled")
		}
		if err != nil {
			return err
		}
		if space != "" {
			proof.AssetID = h.asset
			live, e := wikispaces.WorkflowEvidenceCurrent(ctx, tx, h.tenant, h.community, space, proof)
			if e != nil {
				return e
			}
			if !live {
				return s.finish(ctx, tx, *h, "cancelled")
			}
		}
		if kind == GuardReport && sample == "managed report" {
			var on int
			err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM managed_guard_policies WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND mode<>'off'", h.tenant, h.community, h.asset).Scan(&on)
			if err != nil {
				return err
			}
			if on != 1 {
				return s.finish(ctx, tx, *h, "cancelled")
			}
		}
	}
	if kind == Archived || kind == Removed {
		var deleted, on bool
		err = tx.QueryRowContext(ctx, `SELECT src.content,src.deleted,a.enabled FROM private_knowledge_sources src JOIN private_knowledge_archives a
			ON a.tenant_id=src.tenant_id AND a.community_id=src.community_id AND a.managed_chat_id=src.managed_chat_id
			WHERE src.tenant_id=? AND src.community_id=? AND src.managed_chat_id=? AND src.telegram_message_id=? AND src.revision=?`, h.tenant, h.community, h.asset, msg, revision).Scan(&sample, &deleted, &on)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (kind == Archived && (!on || deleted) || kind == Removed && !deleted) {
			return s.finish(ctx, tx, *h, "cancelled")
		}
		if err != nil {
			return err
		}
	}
	if branch == "" {
		branch, _ = def.DryRun(sample)
	}
	actions := def.Then
	if branch == "otherwise" {
		actions = def.Otherwise
	}
	if h.step >= len(actions) {
		return s.finish(ctx, tx, *h, "done")
	}
	a := actions[h.step]
	now := s.now().UnixMilli()
	due := now
	switch a.Kind {
	case "tag":
		ok, err := memberAllowed(ctx, rawRows(tx), h.tenant, h.community, actor, true)
		if err != nil {
			return err
		}
		if !ok || !latest.AllowTags {
			return s.finish(ctx, tx, *h, "cancelled")
		}
		insert := `INSERT INTO workflow_asset_tags (tenant_id,asset_id,label) VALUES(?,?,?)`
		if s.dialect == database.DialectMySQL {
			insert += " ON DUPLICATE KEY UPDATE label=label"
		} else {
			insert += " ON CONFLICT DO NOTHING"
		}
		if _, err = tx.ExecContext(ctx, insert, h.tenant, h.asset, a.Text); err != nil {
			return err
		}
	case "notice": // The action log is the community's notification inbox.
	case "wait":
		due = now + int64(a.Seconds)*1000
	case "approval":
		ok := false
		if approval != "" {
			ok, err = memberAllowed(ctx, rawRows(tx), h.tenant, h.community, approval, true)
			if err != nil {
				return err
			}
		}
		if !ok {
			if state != "approval" || approval != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET state='approval',approved_by='',branch=?,updated_at=? WHERE tenant_id=? AND id=?`, branch, now, h.tenant, h.run); err != nil {
					return err
				}
			}
			// Key expiry, revocation and rotation can release a parked
			// external head without somebody having to approve it first.
			if kind == External {
				return setDue(ctx, tx, *h, now+externalApprovalRecheck.Milliseconds())
			}
			return setDue(ctx, tx, *h, 0)
		}
	default:
		return ErrInvalid
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO workflow_actions (run_id,step,tenant_id,kind,detail,created_at) VALUES(?,?,?,?,?,?)`, h.run, h.step, h.tenant, a.Kind, a.Text, now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE workflow_runs SET state='running',step=step+1,attempts=0,branch=?,approved_by='',updated_at=? WHERE tenant_id=? AND id=?`, branch, now, h.tenant, h.run); err != nil {
		return err
	}
	if h.step+1 == len(actions) && a.Kind != "wait" {
		return s.finish(ctx, tx, *h, "done")
	}
	return setDue(ctx, tx, *h, due)
}

func setDue(ctx context.Context, tx *sql.Tx, h head, when int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE event_partition_locks SET due_at=? WHERE tenant_id=? AND community_id=? AND asset_id=? AND head_seq=?`, when, h.tenant, h.community, h.asset, h.seq)
	return err
}

func (s *Store) finish(ctx context.Context, tx *sql.Tx, h head, state string) error {
	now := s.now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET state=?,updated_at=? WHERE tenant_id=? AND id=?`, state, now, h.tenant, h.run); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE event_partition_locks SET due_at=CASE WHEN head_seq<tail_seq THEN ? ELSE 0 END,head_seq=head_seq+1
		WHERE tenant_id=? AND community_id=? AND asset_id=? AND head_seq=?`, now, h.tenant, h.community, h.asset, h.seq)
	return err
}

// Lock the partition first in worker, retry and approval paths. A second worker
// may have finished the original action between a rollback and failure logging.
func (s *Store) lockHead(ctx context.Context, tx *sql.Tx, h head) (bool, error) {
	var current int64
	err := tx.QueryRowContext(ctx, `SELECT head_seq FROM event_partition_locks WHERE tenant_id=? AND community_id=? AND asset_id=?`+s.lock(), h.tenant, h.community, h.asset).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return current == h.seq, err
}

func (s *Store) recordFailure(ctx context.Context, h head) error {
	tx, err := s.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	same, err := s.lockHead(ctx, tx, h)
	if err != nil || !same {
		return err
	}
	var attempts, step int
	var state string
	err = tx.QueryRowContext(ctx, `SELECT attempts,step,state FROM workflow_runs WHERE tenant_id=? AND id=?`+s.lock(), h.tenant, h.run).Scan(&attempts, &step, &state)
	if err != nil {
		return err
	}
	if step != h.step {
		return nil
	}
	if h.external && state == "approval" {
		// A temporary error checking a parked credential must not keep
		// the same partition at the front of the ready list indefinitely.
		if err := setDue(ctx, tx, h, s.now().Add(externalApprovalRecheck).UnixMilli()); err != nil {
			return err
		}
		return tx.Commit()
	}
	if state != "running" && state != "queued" {
		return nil
	}
	attempts++
	now := s.now().UnixMilli()
	due := now + (int64(1)<<min(attempts, 8))*1000
	if attempts >= 5 {
		if err := deadLetter(ctx, tx, h, attempts, "execution_failed", now); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET attempts=?,state=?,updated_at=? WHERE tenant_id=? AND id=?`, attempts, state, now, h.tenant, h.run); err != nil {
		return err
	}
	if err := setDue(ctx, tx, h, due); err != nil {
		return err
	}
	return tx.Commit()
}

func deadLetter(ctx context.Context, tx *sql.Tx, h head, attempts int, reason string, now int64) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO event_dead_letters (run_id,tenant_id,reason,created_at) VALUES(?,?,?,?)`, h.run, h.tenant, reason, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET attempts=?,state='failed',updated_at=? WHERE tenant_id=? AND id=?`, attempts, now, h.tenant, h.run); err != nil {
		return err
	}
	return setDue(ctx, tx, h, 0)
}

func (s *Store) Decide(ctx context.Context, cid, id, decision string, expectedStep *int) error {
	switch decision {
	case "approve", "retry":
		if expectedStep == nil || *expectedStep < 0 {
			return ErrConflict
		}
	case "cancel":
	default:
		return ErrInvalid
	}
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	var h head
	h.tenant, h.community, h.run = tc.TenantID, cid, id
	var archived bool
	err = s.db.Raw().QueryRowContext(ctx, `SELECT asset_id,seq,FALSE FROM event_outbox WHERE tenant_id=? AND community_id=? AND public_id=?
		UNION ALL SELECT asset_id,seq,TRUE FROM workflow_event_archive WHERE tenant_id=? AND community_id=? AND id=?`,
		h.tenant, cid, id, h.tenant, cid, id).Scan(&h.asset, &h.seq, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMissing
	}
	if err != nil {
		return err
	}
	if archived {
		ok, err := memberAllowed(ctx, s.db.Scoped().QueryRowContext, h.tenant, cid, tc.ActorID, true)
		if err != nil {
			return err
		}
		if !ok {
			return ErrDenied
		}
		return ErrConflict
	}
	tx, err := s.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	same, err := s.lockHead(ctx, tx, h)
	if err != nil {
		return err
	}
	if !same && decision != "cancel" {
		return ErrConflict
	}
	ok, err := memberAllowed(ctx, rawRows(tx), h.tenant, cid, tc.ActorID, true)
	if err != nil {
		return err
	}
	if !ok {
		return ErrDenied
	}
	var state string
	var step int
	if err := tx.QueryRowContext(ctx, `SELECT state,step FROM workflow_runs WHERE tenant_id=? AND community_id=? AND id=?`+s.lock(), h.tenant, cid, id).Scan(&state, &step); errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	} else if err != nil {
		return err
	}
	if expectedStep != nil && *expectedStep != step {
		return ErrConflict
	}
	if decision == "cancel" {
		if state == "done" || state == "cancelled" {
			return ErrConflict
		}
		if !same {
			if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET state='cancelled',updated_at=? WHERE tenant_id=? AND id=?`, s.now().UnixMilli(), h.tenant, id); err != nil {
				return err
			}
			return tx.Commit()
		}
		if err := s.finish(ctx, tx, h, "cancelled"); err != nil {
			return err
		}
	} else {
		if (decision != "approve" || state != "approval") && (decision != "retry" || state != "failed") {
			return ErrConflict
		}
		if state == "failed" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM event_dead_letters WHERE tenant_id=? AND run_id=?`, h.tenant, id); err != nil {
				return err
			}
		}
		now := s.now().UnixMilli()
		approver := ""
		if decision == "approve" {
			approver = tc.ActorID
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET state='running',approved_by=?,attempts=0,updated_at=? WHERE tenant_id=? AND id=?`, approver, now, h.tenant, id); err != nil {
			return err
		}
		if err := setDue(ctx, tx, h, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
