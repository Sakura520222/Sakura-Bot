// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package userbotpool

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/gotd/td/tgerr"
)

// DeletedMemberScan is the operator-facing summary. Roster matches are kept in
// a tenant-scoped table and never returned with the summary.
type DeletedMemberScan struct {
	ID        string `json:"id"`
	Account   string `json:"account_id"`
	Asset     string `json:"managed_chat_id"`
	Community string `json:"community_id"`
	State     string `json:"state"`
	Error     string `json:"last_error,omitempty"`
	Seen      int    `json:"seen_count"`
	Found     int    `json:"found_count"`
	CreatedMS int64  `json:"created_ms"`
	UpdatedMS int64  `json:"updated_ms"`
}

type deletedMemberWork struct {
	job    DeletedMemberScan
	chat   tenant.ManagedChat
	bot    deletedMemberBot
	offset int
}

type deletedMemberBot struct {
	id, generation int64
	account        string
}

var deletedMemberRequestKey = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

const deletedMemberMaxTries = 5

const deletedMemberSummary = `j.id,j.account_id,j.managed_chat_id,j.community_id,
	j.state,j.last_error,j.seen_count,j.found_count,j.created_ms,j.updated_ms`

const deletedMemberVerifiedGroup = `c.community_id=j.community_id
	AND c.id=j.managed_chat_id AND c.telegram_chat_id=j.telegram_chat_id
	AND c.enabled=TRUE AND c.verified_at IS NOT NULL AND c.chat_type IN ('group','supergroup')`

const deletedMemberTarget = ` JOIN managed_chats c ON c.tenant_id=j.tenant_id AND ` + deletedMemberVerifiedGroup
const deletedMemberTargetExists = `EXISTS(SELECT 1 FROM managed_chats c WHERE c.tenant_id=j.tenant_id AND ` + deletedMemberVerifiedGroup + `)`

const deletedMemberAccount = ` JOIN tenant_userbots a ON a.tenant_id=j.tenant_id AND a.id=j.account_id
	AND a.owner_id=j.actor_id`

func (j *DeletedMemberScan) columns() []any {
	return []any{&j.ID, &j.Account, &j.Asset, &j.Community, &j.State, &j.Error, &j.Seen, &j.Found, &j.CreatedMS, &j.UpdatedMS}
}

func deletedMemberScope(ctx context.Context, chat tenant.ManagedChat) (tenant.Context, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return tc, err
	}
	if chat.TenantID != tc.TenantID || tc.CommunityID != "" && tc.CommunityID != chat.CommunityID {
		return tc, tenant.ErrCrossTenantAccess
	}
	if !chat.Enabled || chat.ID == "" || chat.CommunityID == "" || chat.TelegramChatID >= 0 ||
		(chat.ChatType != tenant.ChatTypeGroup && chat.ChatType != tenant.ChatTypeSupergroup) {
		return tc, ErrNotFound
	}
	if tc.ActorID == "" {
		return tc, ErrIdentity
	}
	return tc, nil
}

func (s *Store) lockDeletedMemberTenant(ctx context.Context, tx *database.TenantTx) (int64, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT id AS tenant_id,`+s.clockSQL()+` FROM tenants WHERE id=? AND status='active'`+s.lock(), tx.TenantID())
	if err != nil {
		return 0, err
	}
	var id string
	var now int64
	if err := row.Scan(&id, &now); errors.Is(err, sql.ErrNoRows) {
		return 0, ErrIdentity
	} else if err != nil {
		return 0, err
	}
	return now, nil
}

func (s *Store) deletedMemberBotPin(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat) (deletedMemberBot, error) {
	var bot deletedMemberBot
	query := `SELECT b.account_id,COALESCE(c.bot_id,0),COALESCE(c.generation,0)
		FROM custom_bot_chat_bindings b LEFT JOIN tenant_custom_bots c
		ON c.tenant_id=b.tenant_id AND c.id=b.account_id AND c.status='active' AND c.credential IS NOT NULL
		WHERE b.tenant_id=? AND b.managed_chat_id=?` + s.lock()
	row, err := tx.QueryRowContext(ctx, query, chat.TenantID, chat.ID)
	if err != nil {
		return bot, err
	}
	err = row.Scan(&bot.account, &bot.id, &bot.generation)
	if errors.Is(err, sql.ErrNoRows) {
		bot.id = s.senderBotID
	} else if err != nil {
		return bot, err
	}
	if bot.id <= 0 {
		return bot, ErrConflict
	}
	return bot, nil
}

// Keep the moderation binding pinned across the asynchronous scan. A removed
// or rotated custom Bot must never silently fall back to the shared Bot.
func (s *Store) deletedMemberBotCurrent() string {
	return `((j.bot_account_id='' AND j.bot_id=` + strconv.FormatInt(s.senderBotID, 10) + `
		AND NOT EXISTS(SELECT 1 FROM custom_bot_chat_bindings b WHERE b.tenant_id=j.tenant_id AND b.managed_chat_id=j.managed_chat_id))
		OR EXISTS(SELECT 1 FROM custom_bot_chat_bindings b JOIN tenant_custom_bots k ON k.tenant_id=b.tenant_id AND k.id=b.account_id
			WHERE b.tenant_id=j.tenant_id AND b.managed_chat_id=j.managed_chat_id AND b.account_id=j.bot_account_id
			AND k.bot_id=j.bot_id AND k.generation=j.bot_generation AND k.status='active' AND k.credential IS NOT NULL))`
}

func (s *Store) StartDeletedMemberScan(ctx context.Context, chat tenant.ManagedChat, accountID, requestKey string) (DeletedMemberScan, error) {
	var job DeletedMemberScan
	tc, err := deletedMemberScope(ctx, chat)
	if err != nil {
		return job, err
	}
	if accountID == "" || !deletedMemberRequestKey.MatchString(requestKey) {
		return job, ErrInput
	}
	if err := s.bill.CheckResourceEntitlement(ctx, "userbots", 1); err != nil {
		return job, err
	}
	digest := sha256.Sum256([]byte(requestKey))
	err = s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		now, err := s.lockDeletedMemberTenant(ctx, tx)
		if err != nil {
			return err
		}
		row, err := tx.QueryRowContext(ctx, `SELECT a.generation FROM tenant_userbots a JOIN managed_chats c ON c.tenant_id=a.tenant_id
			WHERE a.tenant_id=? AND a.id=? AND a.owner_id=? AND a.state='ready' AND a.session_box IS NOT NULL
			AND c.id=? AND c.community_id=? AND c.telegram_chat_id=? AND c.enabled=TRUE AND c.verified_at IS NOT NULL
			AND c.chat_type IN ('group','supergroup') AND `+ownerEligible+s.lock(),
			tc.TenantID, accountID, tc.ActorID, chat.ID, chat.CommunityID, chat.TelegramChatID)
		if err != nil {
			return err
		}
		var generation int64
		if err := row.Scan(&generation); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		row, err = tx.QueryRowContext(ctx, `SELECT `+deletedMemberSummary+` FROM userbot_deleted_member_scans j
			WHERE j.tenant_id=? AND j.community_id=? AND j.managed_chat_id=? AND j.actor_id=? AND j.request_hash=?`+s.lock(),
			tc.TenantID, chat.CommunityID, chat.ID, tc.ActorID, digest[:])
		if err != nil {
			return err
		}
		if err = row.Scan(job.columns()...); err == nil {
			if job.Account != accountID {
				return ErrConflict
			}
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		bot, err := s.deletedMemberBotPin(ctx, tx, chat)
		if err != nil {
			return err
		}
		row, err = tx.QueryRowContext(ctx, `SELECT id FROM userbot_deleted_member_scans
			WHERE tenant_id=? AND bot_id=? AND managed_chat_id=? AND active_scan=1`+s.lock(), tc.TenantID, bot.id, chat.ID)
		if err != nil {
			return err
		}
		var active string
		if err = row.Scan(&active); err == nil {
			return ErrConflict
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		job = DeletedMemberScan{ID: database.NewUUIDv7Hex(), Account: accountID, Asset: chat.ID,
			Community: chat.CommunityID, State: "queued", CreatedMS: now, UpdatedMS: now}
		_, err = tx.ExecContext(ctx, `INSERT INTO userbot_deleted_member_scans
			(id,tenant_id,community_id,managed_chat_id,actor_id,account_id,account_generation,
			 telegram_chat_id,bot_id,bot_account_id,bot_generation,request_hash,state,active_scan,created_ms,updated_ms)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,'queued',1,?,?)`, job.ID, tc.TenantID, chat.CommunityID, chat.ID, tc.ActorID,
			accountID, generation, chat.TelegramChatID, bot.id, bot.account, bot.generation, digest[:], now, now)
		return err
	})
	if err != nil {
		return DeletedMemberScan{}, err
	}
	return job, nil
}

func deletedMemberReadSQL() string {
	return `SELECT ` + deletedMemberSummary + ` FROM userbot_deleted_member_scans j` + deletedMemberAccount + deletedMemberTarget +
		` WHERE j.tenant_id=? AND j.community_id=? AND j.managed_chat_id=? AND j.actor_id=? AND ` + tenantActive + " AND " + ownerEligible
}

func (s *Store) GetDeletedMemberScan(ctx context.Context, chat tenant.ManagedChat, id string) (DeletedMemberScan, error) {
	var job DeletedMemberScan
	tc, err := deletedMemberScope(ctx, chat)
	if err != nil {
		return job, err
	}
	row, err := s.db.Scoped().QueryRowContext(ctx, deletedMemberReadSQL()+` AND j.id=?`, tc.TenantID, chat.CommunityID, chat.ID, tc.ActorID, id)
	if err != nil {
		return job, err
	}
	if err = row.Scan(job.columns()...); errors.Is(err, sql.ErrNoRows) {
		return job, ErrNotFound
	}
	return job, err
}

func (s *Store) ListDeletedMemberScans(ctx context.Context, chat tenant.ManagedChat) ([]DeletedMemberScan, error) {
	tc, err := deletedMemberScope(ctx, chat)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Scoped().QueryContext(ctx, deletedMemberReadSQL()+` ORDER BY j.id DESC LIMIT 30`,
		tc.TenantID, chat.CommunityID, chat.ID, tc.ActorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DeletedMemberScan{}
	for rows.Next() {
		var job DeletedMemberScan
		if err := rows.Scan(job.columns()...); err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

func (s *Store) CancelDeletedMemberScan(ctx context.Context, chat tenant.ManagedChat, id string) error {
	tc, err := deletedMemberScope(ctx, chat)
	if err != nil {
		return err
	}
	return s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if _, err := s.lockDeletedMemberTenant(ctx, tx); err != nil {
			return err
		}
		var job DeletedMemberScan
		row, err := tx.QueryRowContext(ctx, deletedMemberReadSQL()+` AND j.id=?`+s.lock(), tc.TenantID, chat.CommunityID, chat.ID, tc.ActorID, id)
		if err != nil {
			return err
		}
		if err = row.Scan(job.columns()...); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if job.State == "cancelled" {
			return nil
		}
		if job.State != "queued" {
			return ErrConflict
		}
		query := fmt.Sprintf(`UPDATE userbot_deleted_member_scans
			SET state='cancelled',active_scan=NULL,claim_fence='',claim_until=0,last_error='',updated_ms=%s
			WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=? AND actor_id=? AND state='queued'`, s.clockSQL())
		_, err = tx.ExecContext(ctx, query,
			tc.TenantID, chat.CommunityID, chat.ID, id, tc.ActorID)
		return err
	})
}

// A claim only occupies its tenant's scan slot while the matching account
// lease is valid. It becomes available on expiry or worker release.
func (s *Store) deletedMemberScanBusy(tenantSQL string) string {
	return `EXISTS(SELECT 1 FROM userbot_deleted_member_scans q JOIN tenant_userbots b
		ON b.tenant_id=q.tenant_id AND b.id=q.account_id AND b.generation=q.account_generation
		AND b.fence=q.claim_fence WHERE q.tenant_id=` + tenantSQL + ` AND q.state='queued'
		AND q.claim_fence<>'' AND b.state='ready' AND b.lease_until>` + s.clockSQL() + ")"
}

func (s *Store) deletedMemberScanDue() string {
	// This predicate is also used while updating tenant_userbots. The claim
	// deadline avoids a subquery on the account table in that UPDATE. The
	// transactional claim below also verifies the live lease itself.
	clock := s.clockSQL()
	return ` OR (EXISTS(SELECT 1 FROM userbot_deleted_member_scans j
		WHERE j.tenant_id=a.tenant_id AND j.account_id=a.id AND j.actor_id=a.owner_id
		AND j.account_generation=a.generation AND j.state='queued' AND j.next_ms<=` + clock +
		" AND " + deletedMemberTargetExists + " AND " + s.deletedMemberBotCurrent() +
		`) AND NOT EXISTS(SELECT 1 FROM userbot_deleted_member_scans q
				WHERE q.tenant_id=a.tenant_id AND q.state='queued' AND q.claim_until>` + clock +
		") AND NOT " + s.deletedMemberRemovalBusy("a.tenant_id") + ")"
}

func (s *Store) deletedMemberWorkSQL() string {
	return `SELECT ` + deletedMemberSummary + `,j.offset_id,c.telegram_chat_id,COALESCE(c.username,''),c.chat_type,
		j.bot_id,j.bot_account_id,j.bot_generation
		FROM userbot_deleted_member_scans j` + deletedMemberAccount + deletedMemberTarget +
		` WHERE a.tenant_id=? AND a.state='ready' AND a.session_box IS NOT NULL
		AND j.account_generation=a.generation AND j.state='queued' AND ` +
		s.fenceWhere() + " AND " + s.deletedMemberBotCurrent()
}

func scanDeletedMemberWork(row *sql.Row, tid string) (deletedMemberWork, error) {
	var work deletedMemberWork
	var kind string
	err := row.Scan(append(work.job.columns(), &work.offset, &work.chat.TelegramChatID, &work.chat.Username, &kind,
		&work.bot.id, &work.bot.account, &work.bot.generation)...)
	if err == nil {
		work.chat.ID, work.chat.TenantID, work.chat.CommunityID = work.job.Asset, tid, work.job.Community
		work.chat.ChatType, work.chat.Enabled = tenant.ChatType(kind), true
	}
	return work, err
}

func (s *Store) lockDeletedMemberAccount(ctx context.Context, tx *database.TenantTx, l lease) error {
	row, err := tx.QueryRowContext(ctx, `SELECT a.id FROM tenant_userbots a WHERE a.tenant_id=? AND `+s.fenceWhere()+s.lock(), l.args()...)
	if err != nil {
		return err
	}
	var id string
	if err := row.Scan(&id); errors.Is(err, sql.ErrNoRows) {
		return ErrLease
	} else {
		return err
	}
}

func (s *Store) nextDeletedMemberScan(ctx context.Context, l lease) (deletedMemberWork, bool, error) {
	ctx = l.ctx(ctx)
	var work deletedMemberWork
	claimed := false
	err := s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if _, err := s.lockDeletedMemberTenant(ctx, tx); err != nil {
			if errors.Is(err, ErrIdentity) {
				return ErrLease
			}
			return err
		}
		if err := s.lockDeletedMemberAccount(ctx, tx, l); err != nil {
			return err
		}
		// The tenant row serializes this check across all of its UserBot workers.
		query := s.deletedMemberWorkSQL() + ` AND j.next_ms<=` + s.clockSQL() +
			" AND NOT " + s.deletedMemberScanBusy("a.tenant_id") + " AND NOT " + s.deletedMemberRemovalBusy("a.tenant_id") +
			` ORDER BY j.next_ms,j.id LIMIT 1` + s.lock()
		row, err := tx.QueryRowContext(ctx, query, l.args()...)
		if err != nil {
			return err
		}
		if work, err = scanDeletedMemberWork(row, l.tid); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		query = fmt.Sprintf(`UPDATE userbot_deleted_member_scans SET claim_fence=?,claim_until=%s+?
			WHERE tenant_id=? AND account_id=? AND id=? AND state='queued'`, s.clockSQL())
		_, err = tx.ExecContext(ctx, query, l.key, leaseTTL.Milliseconds(), l.tid, l.id, work.job.ID)
		claimed = err == nil
		return err
	})
	return work, claimed && err == nil, err
}

func (s *Store) guardDeletedMemberScan(ctx context.Context, l lease, id string) error {
	ctx = l.ctx(ctx)
	row, err := s.db.Scoped().QueryRowContext(ctx, s.deletedMemberWorkSQL()+` AND j.id=? AND j.claim_fence=a.fence`, append(l.args(), id)...)
	if err != nil {
		return err
	}
	if _, err = scanDeletedMemberWork(row, l.tid); errors.Is(err, sql.ErrNoRows) {
		return ErrLease
	}
	return err
}

func validateDeletedMemberPage(offset int, page CleanupScanPage) error {
	if offset < 0 || offset > cleanupMaxRosterOffset || page.Seen < 0 || page.Seen > cleanupRosterPageSize ||
		page.NextOffset != offset+page.Seen || !page.Done && (page.Seen == 0 || page.NextOffset > cleanupMaxRosterOffset) ||
		len(page.DeletedIDs) > page.Seen {
		return ErrInput
	}
	seen := make(map[int64]bool, len(page.DeletedIDs))
	for _, id := range page.DeletedIDs {
		if id <= 0 || seen[id] {
			return ErrInput
		}
		seen[id] = true
	}
	for id, hash := range page.DeletedAccessHashes {
		if !seen[id] || hash == 0 {
			return ErrInput
		}
	}
	return nil
}

func (s *Store) lockDeletedMemberWork(ctx context.Context, tx *database.TenantTx, l lease, work deletedMemberWork) error {
	if _, err := s.lockDeletedMemberTenant(ctx, tx); err != nil {
		if errors.Is(err, ErrIdentity) {
			return ErrLease
		}
		return err
	}
	if err := s.lockDeletedMemberAccount(ctx, tx, l); err != nil {
		return err
	}
	row, err := tx.QueryRowContext(ctx, s.deletedMemberWorkSQL()+` AND j.id=? AND j.claim_fence=a.fence
		AND j.offset_id=?`+s.lock(), append(l.args(), work.job.ID, work.offset)...)
	if err != nil {
		return err
	}
	current, err := scanDeletedMemberWork(row, l.tid)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrLease
	}
	if err != nil {
		return err
	}
	bot, err := s.deletedMemberBotPin(ctx, tx, current.chat)
	if errors.Is(err, ErrConflict) || err == nil && bot != current.bot {
		return ErrLease
	}
	return err
}

func (s *Store) insertDeletedMemberIDs(ctx context.Context, tx *database.TenantTx, id string, users []int64, sealed map[int64]string) (int, error) {
	if len(users) == 0 {
		return 0, nil
	}
	scope := tx.TenantID()
	lookup := []any{scope, id}
	values := make([]any, 0, 4*len(users))
	for _, user := range users {
		lookup = append(lookup, user)
		var box any
		if sealed[user] != "" {
			box = sealed[user]
		}
		values = append(values, scope, id, user, box)
	}
	row, err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM userbot_deleted_member_scan_items
		WHERE tenant_id=? AND scan_id=? AND telegram_user_id IN (?`+strings.Repeat(",?", len(users)-1)+")", lookup...)
	if err != nil {
		return 0, err
	}
	var prior int
	if err := row.Scan(&prior); err != nil {
		return 0, err
	}
	insert := `INSERT INTO userbot_deleted_member_scan_items (tenant_id,scan_id,telegram_user_id,access_box) VALUES(?,?,?,?)` +
		strings.Repeat(",(?,?,?,?)", len(users)-1)
	if s.dialect == database.DialectMySQL {
		insert += " ON DUPLICATE KEY UPDATE access_box=COALESCE(access_box,VALUES(access_box))"
	} else {
		insert += " ON CONFLICT(tenant_id,scan_id,telegram_user_id) DO UPDATE SET access_box=COALESCE(access_box,excluded.access_box)"
	}
	_, err = tx.ExecContext(ctx, insert, values...)
	return len(users) - prior, err
}

func (s *Store) storeDeletedMemberPage(ctx context.Context, l lease, work deletedMemberWork, page CleanupScanPage, nextSession []byte) error {
	if err := validateDeletedMemberPage(work.offset, page); err != nil {
		return err
	}
	if len(nextSession) == 0 {
		return ErrReauth
	}
	box, err := s.seal(l, "session", nextSession)
	if err != nil {
		return err
	}
	sealed := make(map[int64]string, len(page.DeletedAccessHashes))
	for user, hash := range page.DeletedAccessHashes {
		sealed[user], err = s.keys.EncryptString(strconv.FormatInt(hash, 10), deletedMemberAccessScope(l, work.job.ID, user))
		if err != nil {
			return err
		}
	}
	ctx = l.ctx(ctx)
	return s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lockDeletedMemberWork(ctx, tx, l, work); err != nil {
			return err
		}
		added, err := s.insertDeletedMemberIDs(ctx, tx, work.job.ID, page.DeletedIDs, sealed)
		if err != nil {
			return err
		}
		state, active := "queued", any(1)
		if page.Done {
			state, active = "completed", nil
		}
		query := fmt.Sprintf(`UPDATE userbot_deleted_member_scans SET state=?,active_scan=?,claim_fence='',claim_until=0,
			offset_id=?,seen_count=seen_count+?,found_count=found_count+?,attempts=0,last_error='',updated_ms=%s
			WHERE tenant_id=? AND account_id=? AND id=?`, s.clockSQL())
		_, err = tx.ExecContext(ctx, query, state, active, page.NextOffset, page.Seen, added, l.tid, l.id, work.job.ID)
		if err != nil {
			return err
		}
		// Updating the priority timestamp yields to older ready accounts without
		// introducing an extra sleep for this account.
		args := append([]any{box}, l.args()...)
		query = fmt.Sprintf(`UPDATE tenant_userbots AS a SET session_box=?,last_error='',
			next_ms=CASE WHEN next_ms<%[1]s THEN %[1]s ELSE next_ms END WHERE a.tenant_id=? AND `, s.clockSQL())
		res, err := tx.ExecContext(ctx, query+s.fenceWhere(), args...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrLease
		}
		return nil
	})
}

func (s *Store) retryDeletedMemberScan(ctx context.Context, l lease, work deletedMemberWork, reason error) error {
	ctx = l.ctx(ctx)
	return s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lockDeletedMemberWork(ctx, tx, l, work); err != nil {
			return err
		}
		code, delay := "telegram_unavailable", 10*time.Second
		terminal := false
		flood, flooded := tgerr.AsFloodWait(reason)
		switch {
		case errors.Is(reason, ErrProtected):
			code, terminal = "channel_access_denied", true
		case errors.Is(reason, billing.ErrEntitlementExceeded), errors.Is(reason, billing.ErrSubscriptionReadOnly):
			code, terminal = "plan_limit", true
		case errors.Is(reason, ErrReauth):
			code, terminal = "reauth_required", true
		case errors.Is(reason, ErrMismatch):
			code, terminal = "identity_mismatch", true
		case flooded:
			code, delay = "flood_wait", max(flood, time.Second)
		}
		args := append([]any{terminal, flooded, deletedMemberMaxTries - 1, terminal, flooded, deletedMemberMaxTries - 1,
			flooded, code, delay.Milliseconds(), l.tid, l.id, work.job.ID}, l.args()...)
		query := fmt.Sprintf(`UPDATE userbot_deleted_member_scans
			SET state=CASE WHEN ? OR (NOT ? AND attempts>=?) THEN 'failed' ELSE state END,
			    active_scan=CASE WHEN ? OR (NOT ? AND attempts>=?) THEN NULL ELSE active_scan END,
			    attempts=attempts+CASE WHEN ? THEN 0 ELSE 1 END,claim_fence='',claim_until=0,last_error=?,
			    next_ms=%[1]s+?,updated_ms=%[1]s WHERE tenant_id=? AND account_id=? AND id=?
			    AND EXISTS(SELECT 1 FROM tenant_userbots a WHERE a.tenant_id=? AND `, s.clockSQL())
		res, err := tx.ExecContext(ctx, query+s.fenceWhere()+")", args...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrLease
		}
		return nil
	})
}

func (s *Store) cleanupDeletedMemberScans(ctx context.Context) error {
	query := fmt.Sprintf(`UPDATE userbot_deleted_member_scans AS j
		SET state='cancelled',active_scan=NULL,claim_fence='',claim_until=0,last_error='authorization_changed',updated_ms=%s
		WHERE j.state='queued' AND NOT EXISTS(SELECT 1 FROM tenant_userbots a
		WHERE a.tenant_id=j.tenant_id AND a.id=j.account_id AND a.generation=j.account_generation
		AND a.owner_id=j.actor_id AND a.state='ready' AND a.session_box IS NOT NULL
		AND %s AND `, s.clockSQL(), deletedMemberTargetExists)
	_, err := s.db.Raw().ExecContext(ctx, query+tenantActive+" AND "+ownerEligible+" AND "+s.deletedMemberBotCurrent()+")")
	return err
}
