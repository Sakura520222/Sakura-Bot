// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgerelay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

type CheckChannel func(context.Context, tenant.ManagedChat, int64) error
type held struct {
	holder, fence, job string
	forwardKind        string
	until, next, now   int64
}

func (s *Store) lockDevice(c context.Context, tx *database.TenantTx, p Principal) (held, error) {
	var h held
	row, e := tx.QueryRowContext(c, `SELECT d.holder,d.fence,d.current_job,d.forward_kind,d.lease_until,d.next_ms,`+s.clock()+` FROM edge_relay_devices d WHERE d.tenant_id=? AND d.id=? AND d.generation=? AND d.state='active' AND d.expires_ms>`+s.clock()+" AND "+liveOwner+s.lock(), p.Tenant, p.ID, p.Generation)
	if e != nil {
		return h, e
	}
	e = row.Scan(&h.holder, &h.fence, &h.job, &h.forwardKind, &h.until, &h.next, &h.now)
	if errors.Is(e, sql.ErrNoRows) {
		return h, ErrAuth
	}
	return h, e
}
func (s *Store) scheduleTarget(ctx context.Context, dev, cid, asset string, requireArchive bool) (Principal, tenant.ManagedChat, error) {
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return Principal{}, tenant.ManagedChat{}, e
	}
	p := Principal{ID: dev, Tenant: tc.TenantID, Owner: tc.ActorID}
	e = s.db.Raw().QueryRowContext(ctx, `SELECT d.generation,d.telegram_user_id FROM edge_relay_devices d WHERE d.id=? AND d.tenant_id=? AND d.owner_id=? AND d.state='active' AND d.expires_ms>`+s.clock()+" AND "+liveOwner, dev, p.Tenant, p.Owner).Scan(&p.Generation, &p.TelegramID)
	if errors.Is(e, sql.ErrNoRows) {
		e = ErrDenied
	}
	if e != nil {
		return p, tenant.ManagedChat{}, e
	}
	ch, e := tenantstore.NewRepository(s.db).GetManagedChat(ctx, asset)
	if e != nil || ch.CommunityID != cid || ch.ChatType != tenant.ChatTypeChannel || !ch.Enabled {
		if e != nil && !errors.Is(e, tenantstore.ErrNotFound) {
			return p, tenant.ManagedChat{}, e
		}
		return p, tenant.ManagedChat{}, ErrDenied
	}
	if !requireArchive {
		return p, *ch, nil
	}
	state, e := s.archive.State(ctx, *ch)
	if e != nil {
		return p, *ch, e
	}
	if !state.Enabled {
		return p, *ch, ErrDenied
	}
	return p, *ch, nil
}
func (s *Store) Start(ctx context.Context, device, cid, asset string, days, maxCount int, consent bool, check CheckChannel) (string, error) {
	if check == nil {
		return "", ErrInput
	}
	return s.startHistory(ctx, device, cid, asset, days, maxCount, consent, check, 0, IndexHistoryHooks{})
}

func (s *Store) StartIndexHistory(ctx context.Context, device, cid, asset string, days, maxCount int, consent bool, expectedRevision int64, hooks IndexHistoryHooks) (string, error) {
	if expectedRevision <= 0 {
		return "", ErrInput
	}
	if !hooks.ready() {
		return "", ErrUpstream
	}
	return s.startHistory(ctx, device, cid, asset, days, maxCount, consent, nil, expectedRevision, hooks)
}

func (s *Store) startHistory(ctx context.Context, device, cid, asset string, days, maxCount int, consent bool, check CheckChannel, expectedRevision int64, hooks IndexHistoryHooks) (string, error) {
	if !consent || days < 1 || days > 365 || maxCount < 1 || maxCount > 10000 {
		return "", ErrInput
	}
	indexOnly := expectedRevision > 0
	p, chat, e := s.scheduleTarget(ctx, device, cid, asset, !indexOnly)
	if e != nil {
		return "", e
	}
	if e = s.available(ctx, p.Tenant); e != nil {
		return "", e
	}
	c := p.ctx(ctx)
	var pin IndexHistoryPin
	if indexOnly {
		c = tenant.WithContext(c, tenant.Context{TenantID: p.Tenant, ActorID: p.Owner, CommunityID: chat.CommunityID})
		pin, e = hooks.Authorize(c, chat, p.TelegramID)
		if e == nil && (!pin.valid() || pin.Revision != expectedRevision) {
			e = ErrConflict
		}
	} else {
		e = check(c, chat, p.TelegramID)
	}
	if e != nil {
		return "", e
	}
	id := database.NewUUIDv7Hex()
	e = s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, e := s.lockDevice(c, tx, p)
		if e != nil {
			return e
		}
		if indexOnly {
			if e = hooks.Gate(c, tx, chat, pin, p.TelegramID); e != nil {
				return e
			}
		} else {
			row, err := tx.QueryRowContext(c, `SELECT c.id FROM managed_chats c JOIN private_knowledge_archives a ON a.tenant_id=c.tenant_id AND a.community_id=c.community_id AND a.managed_chat_id=c.id
				WHERE c.tenant_id=? AND c.community_id=? AND c.id=? AND c.telegram_chat_id=? AND c.enabled=TRUE AND c.chat_type='channel' AND a.enabled=TRUE`+s.lock(), p.Tenant, cid, asset, chat.TelegramChatID)
			if err != nil {
				return err
			}
			var target string
			if err = row.Scan(&target); errors.Is(err, sql.ErrNoRows) {
				return ErrDenied
			} else if err != nil {
				return err
			}
		}
		row, e := tx.QueryRowContext(c, `SELECT COUNT(*) FROM edge_history_jobs WHERE tenant_id=? AND device_id=? AND managed_chat_id=? AND state IN ('queued','index_queued') AND expires_ms>?`, p.Tenant, device, asset, h.now)
		if e != nil {
			return e
		}
		var n int
		if e = row.Scan(&n); e != nil {
			return e
		}
		if n != 0 {
			return ErrConflict
		}
		since := time.UnixMilli(h.now).Add(-time.Duration(days) * 24 * time.Hour).Unix()
		if indexOnly {
			_, e = tx.ExecContext(c, `INSERT INTO edge_history_jobs (id,tenant_id,device_id,community_id,managed_chat_id,since_sec,max_messages,state,created_ms,expires_ms,index_main_bot_id,index_revision,index_generation) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, p.Tenant, device, cid, asset, since, maxCount, indexHistoryQueued, h.now, h.now+HistoryJobTTL.Milliseconds(), pin.MainBotID, pin.Revision, pin.Generation)
		} else {
			_, e = tx.ExecContext(c, `INSERT INTO edge_history_jobs (id,tenant_id,device_id,community_id,managed_chat_id,since_sec,max_messages,state,created_ms,expires_ms) VALUES(?,?,?,?,?,?,?,'queued',?,?)`, id, p.Tenant, device, cid, asset, since, maxCount, h.now, h.now+HistoryJobTTL.Milliseconds())
		}
		return e
	})
	return id, e
}
func (s *Store) Jobs(ctx context.Context, device string) ([]JobState, error) {
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return nil, e
	}
	rows, e := s.db.Raw().QueryContext(ctx, `SELECT j.id,j.community_id,j.managed_chat_id,CASE WHEN j.state IN ('queued','index_queued') AND j.expires_ms<=`+s.clock()+` THEN 'expired' WHEN j.state='index_queued' THEN 'queued' ELSE j.state END,j.seen_count,j.saved_count,j.max_messages,j.last_error
		FROM edge_history_jobs j JOIN edge_relay_devices d ON d.tenant_id=j.tenant_id AND d.id=j.device_id WHERE j.tenant_id=? AND j.device_id=? AND d.owner_id=? ORDER BY j.id DESC LIMIT 40`, tc.TenantID, device, tc.ActorID)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []JobState{}
	for rows.Next() {
		var j JobState
		if e := rows.Scan(&j.ID, &j.Community, &j.Asset, &j.State, &j.Seen, &j.Saved, &j.Max, &j.Error); e != nil {
			return nil, e
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
func (s *Store) Cancel(ctx context.Context, device, job string) error {
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return e
	}
	_, e = s.db.Raw().ExecContext(ctx, `UPDATE edge_history_jobs SET state='cancelled' WHERE tenant_id=? AND device_id=? AND id=? AND state IN ('queued','index_queued') AND EXISTS(SELECT 1 FROM edge_relay_devices d WHERE d.tenant_id=edge_history_jobs.tenant_id AND d.id=edge_history_jobs.device_id AND d.owner_id=? AND `+liveOwner+")", tc.TenantID, device, job, tc.ActorID)
	return e
}
func CancelOnPause(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat) error {
	_, e := tx.ExecContext(ctx, `UPDATE edge_history_jobs SET state='cancelled' WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND state='queued'`, chat.TenantID, chat.CommunityID, chat.ID)
	return e
}

func (s *Store) job(c context.Context, tx *database.TenantTx, p Principal, id string) (Work, error) {
	query := `SELECT j.id,j.community_id,j.managed_chat_id,c.telegram_chat_id,COALESCE(c.username,''),j.since_sec,j.created_ms,j.offset_id,j.max_messages-j.seen_count,
		COALESCE(j.index_main_bot_id,0),COALESCE(j.index_revision,0),COALESCE(j.index_generation,0)
		FROM edge_history_jobs j JOIN managed_chats c ON c.tenant_id=j.tenant_id AND c.community_id=j.community_id AND c.id=j.managed_chat_id
		LEFT JOIN private_knowledge_archives a ON a.tenant_id=c.tenant_id AND a.community_id=c.community_id AND a.managed_chat_id=c.id
		WHERE j.tenant_id=? AND j.device_id=? AND j.expires_ms>` + s.clock() + ` AND c.enabled=TRUE AND c.chat_type='channel' AND
		((j.state='queued' AND a.enabled=TRUE AND j.index_main_bot_id IS NULL AND j.index_revision IS NULL AND j.index_generation IS NULL)
		OR (j.state='index_queued' AND j.index_main_bot_id>0 AND j.index_revision>0 AND j.index_generation>0))`
	args := []any{p.Tenant, p.ID}
	if id != "" {
		query += " AND j.id=?"
		args = append(args, id)
	}
	row, e := tx.QueryRowContext(c, query+" ORDER BY j.id LIMIT 1", args...)
	if e != nil {
		return Work{}, e
	}
	var j Work
	e = row.Scan(&j.ID, &j.Community, &j.Asset, &j.Chat, &j.Username, &j.Since, &j.CreatedMS, &j.Offset, &j.Limit, &j.index.MainBotID, &j.index.Revision, &j.index.Generation)
	j.Limit = min(PageSize, j.Limit)
	return j, e
}
func (w Work) chat(tid string) tenant.ManagedChat {
	return tenant.ManagedChat{ID: w.Asset, TenantID: tid, CommunityID: w.Community, TelegramChatID: w.Chat, Username: w.Username, ChatType: tenant.ChatTypeChannel, Enabled: true}
}
func (s *Store) Pull(ctx context.Context, p Principal, instance string, check CheckChannel, index ...IndexHistoryHooks) (*Work, error) {
	if !ID.MatchString(instance) || check == nil {
		return nil, ErrInput
	}
	c := p.ctx(ctx)
	if e := s.available(c, p.Tenant); e != nil {
		return nil, e
	}
	var out *Work
	e := s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, e := s.lockDevice(c, tx, p)
		if e != nil {
			return e
		}
		if h.next > h.now {
			return nil
		}
		job := ""
		fence := ""
		if h.until > h.now && h.job != "" {
			if h.holder != instance || h.forwardKind != "" {
				return nil
			}
			job, fence = h.job, h.fence
		}
		j, e := s.job(c, tx, p, job)
		if errors.Is(e, sql.ErrNoRows) {
			if job != "" {
				_, e = tx.ExecContext(c, `UPDATE edge_relay_devices SET fence='',holder='',current_job='',lease_until=0 WHERE tenant_id=? AND id=?`, p.Tenant, p.ID)
				return e
			}
			return nil
		}
		if e != nil {
			return e
		}
		if fence == "" {
			fence, e = randomHex()
			if e != nil {
				return e
			}
		}
		j.Fence = fence
		j.Until = h.now + LeaseTTL.Milliseconds()
		_, e = tx.ExecContext(c, `UPDATE edge_relay_devices SET holder=?,fence=?,current_job=?,lease_until=?,forward_kind='',forward_plan=NULL WHERE tenant_id=? AND id=? AND generation=?`, instance, fence, j.ID, j.Until, p.Tenant, p.ID, p.Generation)
		out = &j
		return e
	})
	if e != nil || out == nil {
		return out, e
	}
	if out.index.valid() {
		e = ErrUpstream
		if len(index) == 1 && index[0].ready() {
			var current IndexHistoryPin
			current, e = index[0].Authorize(c, out.chat(p.Tenant), p.TelegramID)
			if e == nil && current != out.index {
				e = ErrDenied
			}
		}
	} else {
		e = check(c, out.chat(p.Tenant), p.TelegramID)
	}
	if e != nil {
		_ = s.deferHistoryVerification(ctx, p, Lease{Job: out.ID, Instance: instance, Fence: out.Fence}, e)
		return nil, e
	}
	return out, nil
}
func (s *Store) leased(c context.Context, tx *database.TenantTx, p Principal, l Lease) (held, Work, error) {
	h, e := s.lockDevice(c, tx, p)
	if e != nil {
		return h, Work{}, e
	}
	if h.forwardKind != "" || h.until <= h.now || h.holder != l.Instance || h.fence != l.Fence || h.job != l.Job || !ID.MatchString(l.Fence) {
		return h, Work{}, ErrConflict
	}
	j, e := s.job(c, tx, p, l.Job)
	if errors.Is(e, sql.ErrNoRows) {
		return h, j, ErrConflict
	}
	return h, j, e
}
func (s *Store) Guard(ctx context.Context, p Principal, l Lease) (Work, error) {
	c := p.ctx(ctx)
	var j Work
	if e := s.available(c, p.Tenant); e != nil {
		return j, e
	}
	e := s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, job, e := s.leased(c, tx, p, l)
		if e != nil {
			return e
		}
		j = job
		j.Fence = l.Fence
		j.Until = h.now + LeaseTTL.Milliseconds()
		_, e = tx.ExecContext(c, `UPDATE edge_relay_devices SET lease_until=? WHERE tenant_id=? AND id=? AND generation=? AND fence=?`, j.Until, p.Tenant, p.ID, p.Generation, l.Fence)
		return e
	})
	return j, e
}
func validateReport(r Report, j Work, now int64) error {
	if r.Previous != j.Offset || r.Seen < 0 || r.Seen > j.Limit || len(r.Messages) > r.Seen || (r.Seen == 0 && !r.Done) || r.Offset < 0 || (r.Seen > 0 && (r.Offset <= 0 || j.Offset > 0 && r.Offset >= j.Offset)) {
		return ErrInput
	}
	prev := int64(j.Offset)
	for _, m := range r.Messages {
		if m.ID <= 0 || m.ID < int64(r.Offset) || prev > 0 && m.ID >= prev || m.Date < j.Since || m.Date > now/1000+300 || m.Edited < m.Date || m.Edited > now/1000+300 || strings.TrimSpace(m.Text) == "" || len(m.Text) > vectorstore.MaxTextBytes || !utf8.ValidString(m.Text) {
			return ErrInput
		}
		prev = m.ID
	}
	return nil
}
func (s *Store) Report(ctx context.Context, p Principal, r Report, receipt string, check CheckChannel, index ...IndexHistoryHooks) error {
	if len(receipt) != 64 || check == nil {
		return ErrInput
	}
	c := p.ctx(ctx)
	var prev string
	e := s.db.Raw().QueryRowContext(c, `SELECT last_receipt FROM edge_history_jobs WHERE tenant_id=? AND device_id=? AND id=?`, p.Tenant, p.ID, r.Job).Scan(&prev)
	if errors.Is(e, sql.ErrNoRows) {
		return ErrConflict
	}
	if e != nil {
		return e
	}
	if prev == receipt {
		return nil
	}
	j, e := s.Guard(ctx, p, r.Lease)
	if e != nil {
		return e
	}
	if e = validateReport(r, j, time.Now().UnixMilli()); e != nil {
		return e
	}
	chat := j.chat(p.Tenant)
	var items []knowledgearchive.Mutation
	var hooks IndexHistoryHooks
	if j.index.valid() {
		c = tenant.WithContext(c, tenant.Context{TenantID: p.Tenant, ActorID: p.Owner, CommunityID: chat.CommunityID})
		e = ErrUpstream
		if len(index) == 1 && index[0].ready() {
			hooks = index[0]
			ids := make([]int64, 0, len(r.Messages))
			for _, message := range r.Messages {
				ids = append(ids, message.ID)
			}
			var current IndexHistoryPin
			current, items, e = hooks.Verify(c, chat, p.TelegramID, ids)
			if e == nil && current != j.index {
				e = ErrDenied
			}
			eligible := items[:0]
			for _, item := range items {
				if item.PublishedAt >= j.Since && item.PublishedAt <= j.CreatedMS/1000 {
					eligible = append(eligible, item)
				}
			}
			items = eligible
		}
	} else {
		e = check(c, chat, p.TelegramID)
		items = make([]knowledgearchive.Mutation, 0, len(r.Messages))
		for _, m := range r.Messages {
			items = append(items, knowledgearchive.Mutation{MessageID: m.ID, PublishedAt: m.Date, ChangedAt: m.Edited, Text: m.Text})
		}
	}
	if e != nil {
		_ = s.deferHistoryVerification(ctx, p, r.Lease, e)
		return e
	}
	e = s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		pin := j.index
		h, j, e := s.leased(c, tx, p, r.Lease)
		if e != nil {
			return e
		}
		if e = validateReport(r, j, h.now); e != nil {
			return e
		}
		if j.index != pin || j.chat(p.Tenant).TelegramChatID != chat.TelegramChatID {
			return ErrDenied
		}
		var saved int
		if pin.valid() {
			// Acquire the archive's exclusive chat lock before the enrollment
			// gate takes shared locks. Two devices must not try to upgrade the
			// same shared chat lock while committing independent reports.
			row, err := tx.QueryRowContext(c, `SELECT id FROM managed_chats WHERE tenant_id=? AND community_id=? AND id=? AND telegram_chat_id=? AND enabled=TRUE AND chat_type='channel'`+s.lock(), chat.TenantID, chat.CommunityID, chat.ID, chat.TelegramChatID)
			if err != nil {
				return err
			}
			var asset string
			if err = row.Scan(&asset); errors.Is(err, sql.ErrNoRows) {
				return ErrDenied
			} else if err != nil {
				return err
			}
			if e = hooks.Gate(c, tx, chat, pin, p.TelegramID); e != nil {
				return e
			}
			saved, e = hooks.Import(c, tx, chat, knowledgearchive.VerifiedIndexHistory{
				Since: j.Since, MainBotID: pin.MainBotID, EnrollmentRevision: pin.Revision, Generation: pin.Generation,
				DeviceID: p.ID, Items: items,
			})
		} else {
			saved, e = s.archive.ImportEdgeHistory(c, tx, chat, j.Since, items, p.ID)
		}
		if e != nil {
			return e
		}
		state := j.pendingState()
		if r.Done || r.Seen == j.Limit && j.Limit < PageSize {
			state = "completed"
		}
		res, e := tx.ExecContext(c, `UPDATE edge_history_jobs SET state=CASE WHEN seen_count+?>=max_messages THEN 'completed' ELSE ? END,seen_count=seen_count+?,saved_count=saved_count+?,offset_id=?,last_receipt=?,last_error='',attempts=0 WHERE tenant_id=? AND device_id=? AND id=? AND state=? AND offset_id=?`, r.Seen, state, r.Seen, saved, r.Offset, receipt, p.Tenant, p.ID, r.Job, j.pendingState(), r.Previous)
		if e != nil {
			return e
		}
		if n, e := res.RowsAffected(); e != nil {
			return e
		} else if n != 1 {
			return ErrConflict
		}
		_, e = tx.ExecContext(c, `UPDATE edge_relay_devices SET holder='',fence='',current_job='',lease_until=0,next_ms=? WHERE tenant_id=? AND id=? AND generation=? AND fence=?`, h.now+3000, p.Tenant, p.ID, p.Generation, r.Fence)
		return e
	})
	if j.index.valid() && errors.Is(e, ErrDenied) {
		_ = s.deferHistoryVerification(ctx, p, r.Lease, e)
	}
	return e
}

const historyRetryDelay = 10 * time.Second

// The channel verification service can be unavailable before any Telegram
// history data is read or committed. Release that exact lease for retry,
// leaving the job cursor and source failure count untouched.
func (s *Store) deferHistoryVerification(ctx context.Context, p Principal, l Lease, cause error) error {
	if errors.Is(cause, ErrDenied) {
		return s.Fail(ctx, p, l, "access_denied", 0)
	}
	c := p.ctx(ctx)
	return s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, _, err := s.leased(c, tx, p, l)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(c, `UPDATE edge_relay_devices SET holder='',fence='',current_job='',lease_until=0,next_ms=?
			WHERE tenant_id=? AND id=? AND generation=? AND fence=?`, h.now+historyRetryDelay.Milliseconds(), p.Tenant, p.ID, p.Generation, l.Fence)
		return err
	})
}

func (s *Store) Fail(ctx context.Context, p Principal, l Lease, reason string, waitSec int64) error {
	terminal := false
	switch reason {
	case "access_denied", "local_not_allowed", "session_expired":
		terminal = true
		waitSec = 0
	case "unavailable":
		waitSec = int64(historyRetryDelay / time.Second)
	case "flood_wait":
		if waitSec > 365*86400 {
			terminal = true
			waitSec = 365 * 86400
		}
		if waitSec < 1 {
			return ErrInput
		}
	default:
		return ErrInput
	}
	c := p.ctx(ctx)
	return s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, j, e := s.leased(c, tx, p, l)
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(c, `UPDATE edge_history_jobs SET state=CASE WHEN ? OR (attempts>=4 AND ?<>'flood_wait') THEN 'failed' ELSE state END,last_error=?,attempts=attempts+1 WHERE tenant_id=? AND id=? AND device_id=? AND state=?`, terminal, reason, reason, p.Tenant, l.Job, p.ID, j.pendingState()); e != nil {
			return e
		}
		_, e = tx.ExecContext(c, `UPDATE edge_relay_devices SET holder='',fence='',current_job='',lease_until=0,next_ms=? WHERE tenant_id=? AND id=? AND generation=?`, h.now+waitSec*1000, p.Tenant, p.ID, p.Generation)
		return e
	})
}
