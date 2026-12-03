// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package userbotpool

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const deletedMemberRemovalTicketTTL = 5 * time.Minute

type DeletedMemberRemovalPreview struct {
	Ticket    string `json:"ticket"`
	Count     int    `json:"count"`
	ExpiresMS int64  `json:"expires_ms"`
}

type DeletedMemberRemoval struct {
	ScanID    string `json:"scan_id"`
	State     string `json:"state"`
	Total     int    `json:"total_count"`
	Removed   int    `json:"removed_count"`
	Skipped   int    `json:"skipped_count"`
	Review    int    `json:"review_count"`
	CreatedMS int64  `json:"created_ms"`
	UpdatedMS int64  `json:"updated_ms"`
}

type deletedMemberRemovalWork struct {
	scanID   string
	chat     tenant.ManagedChat
	bot      deletedMemberBot
	userID   int64
	userHash int64
	cursor   int64
}

const deletedMemberRemovalJoin = ` JOIN userbot_deleted_member_removals r ON r.tenant_id=j.tenant_id AND r.scan_id=j.id`
const deletedMemberRemovalSummary = `r.scan_id,r.state,r.total_count,r.removed_count,r.skipped_count,r.review_count,r.created_ms,r.updated_ms`
const deletedMemberRemovalReady = `j.state='completed' AND a.state='ready' AND a.session_box IS NOT NULL
	AND a.generation=j.account_generation`

func (r *DeletedMemberRemoval) columns() []any {
	return []any{&r.ScanID, &r.State, &r.Total, &r.Removed, &r.Skipped, &r.Review, &r.CreatedMS, &r.UpdatedMS}
}

func deletedMemberAccessScope(l lease, scanID string, userID int64) crypto.AADScope {
	return crypto.AADScope{
		TenantID:     l.tid,
		ResourceType: "userbot-deleted-member",
		ResourceID:   l.id + "/" + strconv.FormatInt(l.generation, 10) + "/" + scanID + "/" + strconv.FormatInt(userID, 10),
	}
}

func (s *Store) lockRemovalScan(ctx context.Context, tx *database.TenantTx, tc tenant.Context, chat tenant.ManagedChat, scanID string) (int, error) {
	query := fmt.Sprintf(`SELECT j.found_count,j.bot_id,j.bot_account_id,j.bot_generation FROM userbot_deleted_member_scans j%s
		WHERE j.tenant_id=? AND j.community_id=? AND j.managed_chat_id=? AND j.actor_id=?
		AND j.id=? AND j.telegram_chat_id=? AND `, deletedMemberAccount+deletedMemberTarget) +
		deletedMemberRemovalReady + " AND " + ownerEligible + s.lock()
	row, err := tx.QueryRowContext(ctx, query, tc.TenantID, chat.CommunityID, chat.ID, tc.ActorID, scanID, chat.TelegramChatID)
	if err != nil {
		return 0, err
	}
	var total int
	var pinned deletedMemberBot
	if err := row.Scan(&total, &pinned.id, &pinned.account, &pinned.generation); errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	} else if err != nil {
		return 0, err
	}
	current, err := s.deletedMemberBotPin(ctx, tx, chat)
	if err != nil {
		return 0, err
	}
	if current != pinned || total <= 0 {
		return 0, ErrConflict
	}
	return total, nil
}

func (s *Store) PrepareDeletedMemberRemoval(ctx context.Context, chat tenant.ManagedChat, scanID string) (DeletedMemberRemovalPreview, error) {
	var preview DeletedMemberRemovalPreview
	tc, err := deletedMemberScope(ctx, chat)
	if err != nil {
		return preview, err
	}
	if err := s.bill.CheckResourceEntitlement(ctx, "userbots", 1); err != nil {
		return preview, err
	}
	var entropy [32]byte
	if _, err = rand.Read(entropy[:]); err != nil {
		return preview, err
	}
	preview.Ticket = base64.RawURLEncoding.EncodeToString(entropy[:])
	hash := sha256.Sum256(entropy[:])
	err = s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		now, err := s.lockDeletedMemberTenant(ctx, tx)
		if err != nil {
			return err
		}
		preview.Count, err = s.lockRemovalScan(ctx, tx, tc, chat, scanID)
		if err != nil {
			return err
		}
		preview.ExpiresMS = now + deletedMemberRemovalTicketTTL.Milliseconds()
		row, err := tx.QueryRowContext(ctx, `SELECT state FROM userbot_deleted_member_removals
			WHERE tenant_id=? AND scan_id=?`+s.lock(), tc.TenantID, scanID)
		if err != nil {
			return err
		}
		var state string
		err = row.Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = tx.ExecContext(ctx, `INSERT INTO userbot_deleted_member_removals
				(tenant_id,scan_id,managed_chat_id,ticket_hash,expires_ms,state,total_count,created_ms,updated_ms)
				VALUES (?,?,?,?,?,'prepared',?,?,?)`, tc.TenantID, scanID, chat.ID, hash[:], preview.ExpiresMS, preview.Count, now, now)
			return err
		}
		if err != nil {
			return err
		}
		if state != "prepared" {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE userbot_deleted_member_removals SET ticket_hash=?,expires_ms=?,updated_ms=?
			WHERE tenant_id=? AND scan_id=? AND state='prepared'`, hash[:], preview.ExpiresMS, now, tc.TenantID, scanID)
		return err
	})
	if err != nil {
		return DeletedMemberRemovalPreview{}, err
	}
	return preview, nil
}

func (s *Store) ConfirmDeletedMemberRemoval(ctx context.Context, chat tenant.ManagedChat, scanID, ticket string) (DeletedMemberRemoval, error) {
	var result DeletedMemberRemoval
	tc, err := deletedMemberScope(ctx, chat)
	if err != nil {
		return result, err
	}
	encoding := base64.RawURLEncoding.Strict()
	if len(ticket) != encoding.EncodedLen(32) {
		return result, ErrInput
	}
	entropy, err := encoding.DecodeString(ticket)
	if err != nil || len(entropy) != 32 || encoding.EncodeToString(entropy) != ticket {
		return result, ErrInput
	}
	entitlementErr := s.bill.CheckResourceEntitlement(ctx, "userbots", 1)
	hash := sha256.Sum256(entropy)
	err = s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		now, err := s.lockDeletedMemberTenant(ctx, tx)
		if err != nil {
			return err
		}
		query := fmt.Sprintf(`SELECT %s,r.ticket_hash,r.expires_ms FROM userbot_deleted_member_scans j%s
			WHERE j.tenant_id=? AND j.community_id=? AND j.managed_chat_id=? AND j.actor_id=?
			AND j.id=? AND j.telegram_chat_id=? AND `, deletedMemberRemovalSummary,
			deletedMemberAccount+deletedMemberTarget+deletedMemberRemovalJoin) + ownerEligible + s.lock()
		row, err := tx.QueryRowContext(ctx, query, tc.TenantID, chat.CommunityID, chat.ID, tc.ActorID, scanID, chat.TelegramChatID)
		if err != nil {
			return err
		}
		var stored []byte
		var expiry int64
		if err := row.Scan(append(result.columns(), &stored, &expiry)...); errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		} else if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(stored, hash[:]) != 1 {
			return ErrConflict
		}
		if result.State != "prepared" {
			return nil
		}
		if entitlementErr != nil {
			return entitlementErr
		}
		total, err := s.lockRemovalScan(ctx, tx, tc, chat, scanID)
		if err != nil {
			return err
		}
		if now >= expiry || result.Total != total {
			return ErrConflict
		}
		row, err = tx.QueryRowContext(ctx, `SELECT scan_id FROM userbot_deleted_member_removals
			WHERE tenant_id=? AND managed_chat_id=? AND active_run=1`+s.lock(), tc.TenantID, chat.ID)
		if err != nil {
			return err
		}
		var active string
		if err := row.Scan(&active); err == nil {
			return ErrConflict
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE userbot_deleted_member_removals SET state='queued',active_run=1,created_ms=?,updated_ms=?
			WHERE tenant_id=? AND scan_id=? AND state='prepared'`, now, now, tc.TenantID, scanID)
		result.State, result.CreatedMS, result.UpdatedMS = "queued", now, now
		return err
	})
	if err != nil {
		return DeletedMemberRemoval{}, err
	}
	return result, nil
}

func (s *Store) GetDeletedMemberRemoval(ctx context.Context, chat tenant.ManagedChat, scanID string) (DeletedMemberRemoval, error) {
	var result DeletedMemberRemoval
	tc, err := deletedMemberScope(ctx, chat)
	if err != nil {
		return result, err
	}
	query := `SELECT ` + deletedMemberRemovalSummary + ` FROM userbot_deleted_member_scans j` +
		deletedMemberAccount + deletedMemberTarget + deletedMemberRemovalJoin +
		` WHERE j.tenant_id=? AND j.community_id=? AND j.managed_chat_id=? AND j.actor_id=?
		AND j.id=? AND j.telegram_chat_id=? AND r.state<>'prepared' AND ` + tenantActive + " AND " + ownerEligible
	row, err := s.db.Scoped().QueryRowContext(ctx, query, tc.TenantID, chat.CommunityID, chat.ID, tc.ActorID, scanID, chat.TelegramChatID)
	if err != nil {
		return result, err
	}
	if err := row.Scan(result.columns()...); errors.Is(err, sql.ErrNoRows) {
		return result, ErrNotFound
	} else {
		return result, err
	}
}

func (s *Store) deletedMemberRemovalBusy(tenantSQL string) string {
	return `EXISTS(SELECT 1 FROM userbot_deleted_member_removals p WHERE p.tenant_id=` + tenantSQL +
		` AND p.state='queued' AND p.claim_until>` + s.clockSQL() + ")"
}

func (s *Store) deletedMemberRemovalDue() string {
	clock := s.clockSQL()
	return ` OR (EXISTS(SELECT 1 FROM userbot_deleted_member_scans j JOIN userbot_deleted_member_removals r
		ON r.tenant_id=j.tenant_id AND r.scan_id=j.id
		WHERE j.tenant_id=a.tenant_id AND j.account_id=a.id AND j.actor_id=a.owner_id
		AND j.account_generation=a.generation AND j.state='completed' AND r.state='queued' AND r.dispatch_user_id=0
		AND ` + deletedMemberTargetExists + " AND " + s.deletedMemberBotCurrent() +
		`) AND NOT EXISTS(SELECT 1 FROM userbot_deleted_member_scans q
			WHERE q.tenant_id=a.tenant_id AND q.state='queued' AND q.claim_until>` + clock +
		") AND NOT " + s.deletedMemberRemovalBusy("a.tenant_id") + ")"
}

func (s *Store) deletedMemberRemovalWorkSQL() string {
	return fmt.Sprintf(`SELECT j.id,r.cursor_user_id,r.dispatch_user_id,c.id,c.community_id,c.telegram_chat_id,
		COALESCE(c.username,''),c.chat_type,j.bot_id,j.bot_account_id,j.bot_generation
		FROM userbot_deleted_member_scans j%s WHERE a.tenant_id=? AND r.state='queued' AND `,
		deletedMemberAccount+deletedMemberTarget+deletedMemberRemovalJoin) + deletedMemberRemovalReady +
		" AND " + s.fenceWhere() + " AND " + s.deletedMemberBotCurrent()
}

func scanDeletedMemberRemovalWork(row *sql.Row, tid string) (deletedMemberRemovalWork, error) {
	var work deletedMemberRemovalWork
	var kind string
	err := row.Scan(&work.scanID, &work.cursor, &work.userID, &work.chat.ID, &work.chat.CommunityID, &work.chat.TelegramChatID,
		&work.chat.Username, &kind, &work.bot.id, &work.bot.account, &work.bot.generation)
	work.chat.TenantID, work.chat.ChatType, work.chat.Enabled = tid, tenant.ChatType(kind), true
	return work, err
}

func (s *Store) lockRemovalWorker(ctx context.Context, tx *database.TenantTx, l lease) (int64, error) {
	now, err := s.lockDeletedMemberTenant(ctx, tx)
	if errors.Is(err, ErrIdentity) {
		return 0, ErrLease
	}
	if err != nil {
		return 0, err
	}
	return now, s.lockDeletedMemberAccount(ctx, tx, l)
}

func (s *Store) checkRemovalBotPin(ctx context.Context, tx *database.TenantTx, work deletedMemberRemovalWork) error {
	bot, err := s.deletedMemberBotPin(ctx, tx, work.chat)
	if errors.Is(err, ErrConflict) || err == nil && bot != work.bot {
		return ErrLease
	}
	return err
}

func (s *Store) nextDeletedMemberRemoval(ctx context.Context, l lease) (deletedMemberRemovalWork, bool, error) {
	ctx = l.ctx(ctx)
	var work deletedMemberRemovalWork
	claimed := false
	err := s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		now, err := s.lockRemovalWorker(ctx, tx, l)
		if err != nil {
			return err
		}
		query := s.deletedMemberRemovalWorkSQL() + ` AND r.dispatch_user_id=0 AND NOT ` +
			s.deletedMemberScanBusy("a.tenant_id") + " AND NOT " + s.deletedMemberRemovalBusy("a.tenant_id") +
			` ORDER BY r.created_ms,r.scan_id LIMIT 1` + s.lock()
		row, err := tx.QueryRowContext(ctx, query, l.args()...)
		if err != nil {
			return err
		}
		if work, err = scanDeletedMemberRemovalWork(row, l.tid); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if err = s.checkRemovalBotPin(ctx, tx, work); err != nil {
			return err
		}
		row, err = tx.QueryRowContext(ctx, `SELECT telegram_user_id,access_box FROM userbot_deleted_member_scan_items
			WHERE tenant_id=? AND scan_id=? AND telegram_user_id>? ORDER BY telegram_user_id LIMIT 1`, l.tid, work.scanID, work.cursor)
		if err != nil {
			return err
		}
		var accessBox sql.NullString
		if err = row.Scan(&work.userID, &accessBox); errors.Is(err, sql.ErrNoRows) {
			_, err = tx.ExecContext(ctx, `UPDATE userbot_deleted_member_removals
				SET state=CASE WHEN total_count=removed_count+skipped_count THEN 'completed' ELSE 'failed' END,
				active_run=NULL,updated_ms=? WHERE tenant_id=? AND scan_id=? AND state='queued'`, now, l.tid, work.scanID)
			return err
		} else if err != nil {
			return err
		}
		if accessBox.Valid {
			plain, err := s.keys.DecryptString(accessBox.String, deletedMemberAccessScope(l, work.scanID, work.userID))
			if err == nil {
				work.userHash, err = strconv.ParseInt(plain, 10, 64)
			}
			if err != nil || work.userHash == 0 {
				if err := insertRemovalItem(ctx, tx, work, string(RemovalReview), now); err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `UPDATE userbot_deleted_member_removals SET state='review',active_run=NULL,
					review_count=review_count+1,updated_ms=? WHERE tenant_id=? AND scan_id=? AND state='queued'`, now, l.tid, work.scanID)
				return err
			}
		}
		if err := insertRemovalItem(ctx, tx, work, "dispatching", now); err != nil {
			return err
		}
		query = fmt.Sprintf(`UPDATE userbot_deleted_member_removals
			SET dispatch_user_id=?,claim_fence=?,claim_until=%s+?,updated_ms=?
			WHERE tenant_id=? AND scan_id=? AND state='queued' AND dispatch_user_id=0
			AND EXISTS(SELECT 1 FROM tenant_userbots a WHERE a.tenant_id=? AND `, s.clockSQL()) + s.fenceWhere() + ")"
		args := append([]any{work.userID, l.key, leaseTTL.Milliseconds(), now, l.tid, work.scanID}, l.args()...)
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if err = requireRemovalChange(result); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return work, claimed && err == nil, err
}

func insertRemovalItem(ctx context.Context, tx *database.TenantTx, work deletedMemberRemovalWork, state string, now int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO userbot_deleted_member_removal_items
		(tenant_id,scan_id,telegram_user_id,state,updated_ms) VALUES (?,?,?,?,?)`,
		tx.TenantID(), work.scanID, work.userID, state, now)
	return err
}

func (s *Store) deletedMemberRemovalDispatchSQL() string {
	return s.deletedMemberRemovalWorkSQL() + ` AND j.id=? AND r.dispatch_user_id=? AND r.claim_fence=a.fence AND r.claim_until>` + s.clockSQL() +
		` AND EXISTS(SELECT 1 FROM userbot_deleted_member_removal_items i
			WHERE i.tenant_id=r.tenant_id AND i.scan_id=r.scan_id AND i.telegram_user_id=r.dispatch_user_id AND i.state='dispatching')`
}

func (s *Store) guardDeletedMemberRemoval(ctx context.Context, l lease, scanID string, userID int64) error {
	ctx = l.ctx(ctx)
	if err := s.bill.CheckResourceEntitlement(ctx, "userbots", 1); err != nil {
		return err
	}
	row, err := s.db.Scoped().QueryRowContext(ctx, s.deletedMemberRemovalDispatchSQL(), append(l.args(), scanID, userID)...)
	if err != nil {
		return err
	}
	if _, err = scanDeletedMemberRemovalWork(row, l.tid); errors.Is(err, sql.ErrNoRows) {
		return ErrLease
	}
	return err
}

func (s *Store) storeDeletedMemberRemovalOutcome(ctx context.Context, l lease, work deletedMemberRemovalWork, outcome RemovalOutcome, nextSession []byte) error {
	switch outcome {
	case RemovalRemoved, RemovalSkipped, RemovalReview:
	default:
		return ErrInput
	}
	var box string
	if len(nextSession) > 0 {
		var err error
		box, err = s.seal(l, "session", nextSession)
		if err != nil {
			return err
		}
	}
	ctx = l.ctx(ctx)
	return s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		now, err := s.lockRemovalWorker(ctx, tx, l)
		if err != nil {
			return err
		}
		row, err := tx.QueryRowContext(ctx, s.deletedMemberRemovalDispatchSQL()+s.lock(), append(l.args(), work.scanID, work.userID)...)
		if err != nil {
			return err
		}
		current, err := scanDeletedMemberRemovalWork(row, l.tid)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLease
		}
		if err != nil {
			return err
		}
		if err = s.checkRemovalBotPin(ctx, tx, current); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE userbot_deleted_member_removal_items SET state=?,updated_ms=?
			WHERE tenant_id=? AND scan_id=? AND telegram_user_id=? AND state='dispatching'`, string(outcome), now, l.tid, work.scanID, work.userID)
		if err != nil {
			return err
		}
		if err = requireRemovalChange(result); err != nil {
			return err
		}
		isReview := outcome == RemovalReview
		removed, skipped := outcome == RemovalRemoved, outcome == RemovalSkipped
		query := `UPDATE userbot_deleted_member_removals
			SET state=CASE WHEN ? THEN 'review' WHEN removed_count+skipped_count+1=total_count THEN 'completed' ELSE state END,
			    active_run=CASE WHEN ? OR removed_count+skipped_count+1=total_count THEN NULL ELSE active_run END,
			    removed_count=removed_count+?,skipped_count=skipped_count+?,review_count=review_count+?,
			    cursor_user_id=?,dispatch_user_id=0,claim_fence='',claim_until=0,updated_ms=?
			WHERE tenant_id=? AND scan_id=? AND state='queued' AND dispatch_user_id=? AND claim_fence=? AND claim_until>` +
			s.clockSQL() + " AND EXISTS(SELECT 1 FROM tenant_userbots a WHERE a.tenant_id=? AND " + s.fenceWhere() + ")"
		args := append([]any{isReview, isReview, removed, skipped, isReview, work.userID, now, l.tid, work.scanID, work.userID, l.key}, l.args()...)
		result, err = tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if err = requireRemovalChange(result); err != nil {
			return err
		}
		if box != "" {
			query = `UPDATE tenant_userbots AS a SET session_box=?,next_ms=CASE WHEN next_ms<? THEN ? ELSE next_ms END
				WHERE a.tenant_id=? AND ` + s.fenceWhere()
			result, err = tx.ExecContext(ctx, query, append([]any{box, now, now}, l.args()...)...)
			if err != nil {
				return err
			}
			return requireRemovalChange(result)
		}
		return nil
	})
}

func requireRemovalChange(result sql.Result) error {
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrLease
	}
	return err
}

func (s *Store) cleanupDeletedMemberRemovals(ctx context.Context) error {
	clock := s.clockSQL()
	// Expiry is ambiguous, even if the worker stopped before its RPC. Closing
	// both records together prevents another process from resending the item.
	expired := fmt.Sprintf(`UPDATE userbot_deleted_member_removals r JOIN userbot_deleted_member_scans j
		ON j.tenant_id=r.tenant_id AND j.id=r.scan_id JOIN userbot_deleted_member_removal_items i
		ON i.tenant_id=r.tenant_id AND i.scan_id=r.scan_id AND i.telegram_user_id=r.dispatch_user_id AND i.state='dispatching'
		SET r.state='review',r.active_run=NULL,r.review_count=r.review_count+1,
			r.cursor_user_id=i.telegram_user_id,r.dispatch_user_id=0,r.claim_fence='',r.claim_until=0,r.updated_ms=%[1]s,
			i.state='review',i.updated_ms=%[1]s
		WHERE r.state='queued' AND r.claim_until>0 AND (r.claim_until<=%[1]s OR NOT EXISTS(
			SELECT 1 FROM tenant_userbots a WHERE a.tenant_id=j.tenant_id AND a.id=j.account_id
			AND a.generation=j.account_generation AND a.fence=r.claim_fence AND a.state='ready' AND a.lease_until>%[1]s
		))`, clock)
	if _, err := s.db.Raw().ExecContext(ctx, expired); err != nil {
		return err
	}
	query := fmt.Sprintf(`UPDATE userbot_deleted_member_removals r JOIN userbot_deleted_member_scans j
		ON j.tenant_id=r.tenant_id AND j.id=r.scan_id
		SET r.state='failed',r.active_run=NULL,r.updated_ms=%s
		WHERE r.state='queued' AND r.dispatch_user_id=0
		AND NOT EXISTS(SELECT 1 FROM tenant_userbots a WHERE a.tenant_id=j.tenant_id AND a.id=j.account_id
		AND a.owner_id=j.actor_id AND `, clock) + deletedMemberRemovalReady + " AND " + tenantActive +
		" AND " + ownerEligible + " AND " + deletedMemberTargetExists + " AND " + s.deletedMemberBotCurrent() + ")"
	_, err := s.db.Raw().ExecContext(ctx, query)
	return err
}
