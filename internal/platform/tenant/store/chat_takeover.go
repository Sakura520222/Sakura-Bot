// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	ErrChatCreatorRequired  = errors.New("only the current Telegram creator may request a takeover")
	ErrChatTakeoverIdentity = errors.New("the Telegram receipt must belong to the linked platform identity")
	ErrChatTakeoverDenied   = errors.New("the actor cannot administer the target community")
	ErrChatTakeoverMissing  = errors.New("the chat is no longer bound outside the target community")
	ErrChatTakeoverPage     = errors.New("invalid takeover list page")
)

const chatTakeoverPageSize, maxChatTakeoverPage = 50, 1000

// ChatTakeover is the tenant-facing record. The other tenant, its asset ID, and
// platform or Telegram user identities are kept out of both projections.
type ChatTakeover struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	TelegramChatID string    `json:"telegram_chat_id"`
	CreatedAt      time.Time `json:"created_at"`
	Direction      string    `json:"direction"`
	Status         string    `json:"status"`
	ReviewBy       string    `json:"review_by"`
}

type ChatTakeoverPage struct {
	Items    []ChatTakeover `json:"items"`
	NextPage int            `json:"next_page,omitempty"`
}

type takeoverQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func checkTakeoverMember(ctx context.Context, db takeoverQuerier, tc tenant.Context, community string, lock bool) (bool, error) {
	query := `SELECT m.role,COALESCE(g.role,'') FROM tenant_members m
		JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
		JOIN platform_users u ON u.id=m.user_id AND u.status='active'
		JOIN communities c ON c.tenant_id=m.tenant_id AND c.id=?
		LEFT JOIN team_community_grants g ON g.tenant_id=m.tenant_id AND g.user_id=m.user_id AND g.community_id=c.id
		WHERE m.tenant_id=? AND m.user_id=? AND m.status='active'`
	if lock {
		query += " FOR SHARE"
	}
	var role, communityRole string
	err := db.QueryRowContext(ctx, query, community, tc.TenantID, tc.ActorID).Scan(&role, &communityRole)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrChatTakeoverDenied
	}
	if err != nil {
		return false, err
	}
	admin := role == tenant.RoleTenantOwner || role == tenant.RoleTenantAdmin
	if !admin && (role != tenant.RoleCommunityMember || communityRole != tenant.RoleCommunityAdmin) {
		return false, ErrChatTakeoverDenied
	}
	return admin, nil
}

func checkTakeoverIdentity(ctx context.Context, db takeoverQuerier, tc tenant.Context, telegramID int64, lock bool) error {
	query := `SELECT i.subject FROM user_identities i
		JOIN tenant_members m ON m.user_id=i.user_id
		WHERE m.tenant_id=? AND m.user_id=? AND i.provider='telegram_oidc' AND i.subject=? AND m.status='active'`
	if lock {
		query += " FOR SHARE"
	}
	var subject string
	err := db.QueryRowContext(ctx, query, tc.TenantID, tc.ActorID, strconv.FormatInt(telegramID, 10)).Scan(&subject)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrChatTakeoverIdentity
	}
	return err
}

// RequestChatTakeover creates an audited request and a durable notice for the
// current tenant's administrators. The request itself confers no asset access.
func (o *OnboardingService) RequestChatTakeover(ctx context.Context, community, token string, botID int64, verifier ChatBindVerifier) (ChatTakeover, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return ChatTakeover{}, err
	}
	digest, ok := bindDigest(token)
	if !ok || tc.ActorID == "" || botID <= 0 {
		return ChatTakeover{}, ErrInvalidBindChallenge
	}
	if verifier == nil {
		return ChatTakeover{}, ErrBotNotReady
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw := o.repo.platform.Raw()
	if _, err := checkTakeoverMember(ctx, raw, tc, community, false); err != nil {
		return ChatTakeover{}, err
	}
	receipt, err := o.loadReceipt(ctx, tc, community, digest[:], botID)
	if err != nil {
		return ChatTakeover{}, err
	}
	if receipt.managedChatID.Valid {
		return ChatTakeover{}, ErrInvalidBindChallenge
	}
	if !receipt.userID.Valid || !receipt.chatID.Valid {
		return ChatTakeover{}, ErrBindReceiptRequired
	}
	telegramID, chatID := receipt.userID.Int64, receipt.chatID.Int64
	if telegramID <= 0 || chatID >= 0 {
		return ChatTakeover{}, ErrInvalidBindChat
	}
	if err := checkTakeoverIdentity(ctx, raw, tc, telegramID, false); err != nil {
		return ChatTakeover{}, err
	}
	info, err := verifier.VerifyChat(ctx, chatID, telegramID)
	if err != nil {
		return ChatTakeover{}, err
	}
	if !info.Creator {
		return ChatTakeover{}, ErrChatCreatorRequired
	}
	if receipt.isChannel && info.Type != tenant.ChatTypeChannel ||
		!receipt.isChannel && info.Type != tenant.ChatTypeGroup && info.Type != tenant.ChatTypeSupergroup {
		return ChatTakeover{}, ErrInvalidBindChat
	}
	return o.recordChatTakeover(ctx, tc, community, digest[:], botID, chatID, telegramID, info.Title)
}

func (o *OnboardingService) recordChatTakeover(ctx context.Context, tc tenant.Context, community string, digest []byte, botID, chatID, telegramID int64, title string) (ChatTakeover, error) {
	// Platform-owned operation. Resolving the unique chat binding and inserting
	// the two tenant-owned rows must happen in the same transaction.
	tx, err := o.repo.platform.Raw().BeginTx(ctx, nil)
	if err != nil {
		return ChatTakeover{}, err
	}
	defer tx.Rollback()
	if _, err := checkTakeoverMember(ctx, tx, tc, community, true); err != nil {
		return ChatTakeover{}, err
	}
	if err := checkTakeoverIdentity(ctx, tx, tc, telegramID, true); err != nil {
		return ChatTakeover{}, err
	}
	var present int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM chat_bind_challenges
		WHERE tenant_id=? AND community_id=? AND actor_id=? AND challenge_hash=? AND bot_id=?
		AND telegram_chat_id=? AND telegram_user_id=? AND managed_chat_id IS NULL AND expires_at>UTC_TIMESTAMP(6)
		FOR UPDATE`, tc.TenantID, community, tc.ActorID, digest, botID, chatID, telegramID).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return ChatTakeover{}, ErrInvalidBindChallenge
	}
	if err != nil {
		return ChatTakeover{}, err
	}
	var sourceAsset, sourceTenant, sourceCommunity string
	//nolint:tenantsql // Global Telegram chat IDs resolve exactly one existing owner. This row is never returned.
	err = tx.QueryRowContext(ctx, `SELECT id,tenant_id,community_id FROM managed_chats WHERE telegram_chat_id=? FOR UPDATE`, chatID).
		Scan(&sourceAsset, &sourceTenant, &sourceCommunity)
	if errors.Is(err, sql.ErrNoRows) || err == nil && sourceTenant == tc.TenantID && sourceCommunity == community {
		return ChatTakeover{}, ErrChatTakeoverMissing
	}
	if err != nil {
		return ChatTakeover{}, err
	}
	var requestID string
	var createdMS int64
	err = tx.QueryRowContext(ctx, `SELECT id,title,created_at_ms FROM managed_chat_takeover_requests
		WHERE tenant_id=? AND community_id=? AND actor_id=? AND source_asset_id=?`,
		tc.TenantID, community, tc.ActorID, sourceAsset).Scan(&requestID, &title, &createdMS)
	if errors.Is(err, sql.ErrNoRows) {
		requestID = database.NewUUIDv7Hex()
		createdMS = time.Now().UTC().UnixMilli()
		title = strings.TrimSpace(title)
		if chars := []rune(title); len(chars) > 255 {
			title = string(chars[:255])
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO managed_chat_takeover_requests
			(id,tenant_id,community_id,actor_id,source_asset_id,telegram_chat_id,title,created_at_ms)
			VALUES(?,?,?,?,?,?,?,?)`, requestID, tc.TenantID, community, tc.ActorID, sourceAsset, chatID, title, createdMS); err != nil {
			return ChatTakeover{}, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO managed_chat_takeover_notices
			(request_id,tenant_id,community_id,telegram_chat_id,title,created_at_ms)
			VALUES(?,?,?,?,?,?)`, requestID, sourceTenant, sourceCommunity, chatID, title, createdMS); err != nil {
			return ChatTakeover{}, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO system_audit_logs(tenant_id,action,actor,target,params_summary,success,message)
			VALUES(?,'chat.takeover.requested',?,?,'{}',TRUE,'Telegram creator verified'),
			(?,'chat.takeover.received','system',?,'{}',TRUE,'Takeover request available for review')`,
			tc.TenantID, tc.ActorID, requestID, sourceTenant, requestID); err != nil {
			return ChatTakeover{}, err
		}
		if err := audit.AppendTenantTx(ctx, tx, audit.Entry{Action: "chat.takeover.requested", Actor: tc.ActorID, Target: requestID, Success: true}); err != nil {
			return ChatTakeover{}, err
		}
		if sourceTenant != tc.TenantID {
			// The locked binding determines the receiving tenant. The outgoing
			// applicant's identity is private to their own tenant.
			sourceCtx := tenant.WithContext(ctx, tenant.Context{TenantID: sourceTenant, CommunityID: sourceCommunity})
			if err := audit.AppendTenantTx(sourceCtx, tx, audit.Entry{Action: "chat.takeover.received", Actor: "system", Target: requestID, Success: true}); err != nil {
				return ChatTakeover{}, err
			}
		}
	} else if err != nil {
		return ChatTakeover{}, err
	}
	if err := tx.Commit(); err != nil {
		return ChatTakeover{}, err
	}
	return ChatTakeover{ID: requestID, Title: title, TelegramChatID: strconv.FormatInt(chatID, 10),
		CreatedAt: time.UnixMilli(createdMS).UTC(), Direction: "outgoing", Status: "pending", ReviewBy: "source_admin"}, nil
}

// ListChatTakeovers derives the present binding state without any capability to
// change it. Incoming notices are limited to the original tenant administrators.
func (o *OnboardingService) ListChatTakeovers(ctx context.Context, community string) ([]ChatTakeover, error) {
	page, err := o.ListChatTakeoverPage(ctx, community, 1)
	return page.Items, err
}

func (o *OnboardingService) ListChatTakeoverPage(ctx context.Context, community string, number int) (ChatTakeoverPage, error) {
	if number < 1 || number > maxChatTakeoverPage {
		return ChatTakeoverPage{}, ErrChatTakeoverPage
	}
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return ChatTakeoverPage{}, err
	}
	// Read ACLs and both projections from one snapshot. A concurrent membership
	// change must not separate authorization from the selected notice rows.
	tx, err := o.repo.platform.Raw().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ChatTakeoverPage{}, err
	}
	defer tx.Rollback()
	admin, err := checkTakeoverMember(ctx, tx, tc, community, false)
	if err != nil {
		return ChatTakeoverPage{}, err
	}
	const bindingState = `CASE WHEN c.id IS NULL THEN 'released' WHEN c.id=r.source_asset_id THEN 'pending'
		WHEN c.tenant_id=r.tenant_id AND c.community_id=r.community_id THEN 'bound' ELSE 'superseded' END`
	rows, err := tx.QueryContext(ctx, `SELECT items.id,items.title,items.telegram_chat_id,items.created_at_ms,items.direction,items.status
		FROM (
			SELECT r.id,r.title,r.telegram_chat_id,r.created_at_ms,'outgoing' AS direction,`+bindingState+` AS status
			FROM managed_chat_takeover_requests r LEFT JOIN managed_chats c ON c.telegram_chat_id=r.telegram_chat_id
			WHERE r.tenant_id=? AND r.community_id=? AND r.actor_id=?
			UNION ALL
			SELECT n.request_id,COALESCE(n.title,r.title),COALESCE(n.telegram_chat_id,r.telegram_chat_id),
			       COALESCE(n.created_at_ms,r.created_at_ms),'incoming' AS direction,
			       CASE WHEN r.id IS NULL THEN 'superseded' ELSE `+bindingState+` END AS status
			FROM managed_chat_takeover_notices n LEFT JOIN managed_chat_takeover_requests r ON r.id=n.request_id
			LEFT JOIN managed_chats c ON c.telegram_chat_id=r.telegram_chat_id
			WHERE n.tenant_id=? AND n.community_id=? AND ?
			  AND (r.id IS NOT NULL OR (n.title IS NOT NULL AND n.telegram_chat_id IS NOT NULL AND n.created_at_ms IS NOT NULL))
		) items ORDER BY items.created_at_ms DESC,items.id DESC LIMIT ? OFFSET ?`,
		tc.TenantID, community, tc.ActorID, tc.TenantID, community, admin, chatTakeoverPageSize+1, (number-1)*chatTakeoverPageSize)
	if err != nil {
		return ChatTakeoverPage{}, err
	}
	defer rows.Close()
	page := ChatTakeoverPage{Items: make([]ChatTakeover, 0, chatTakeoverPageSize)}
	for rows.Next() {
		if len(page.Items) == chatTakeoverPageSize {
			if number < maxChatTakeoverPage {
				page.NextPage = number + 1
			}
			break
		}
		var v ChatTakeover
		var chatID, createdMS int64
		if err := rows.Scan(&v.ID, &v.Title, &chatID, &createdMS, &v.Direction, &v.Status); err != nil {
			return ChatTakeoverPage{}, err
		}
		v.TelegramChatID = strconv.FormatInt(chatID, 10)
		v.CreatedAt = time.UnixMilli(createdMS).UTC()
		if v.Status == "pending" {
			v.ReviewBy = "source_admin"
		}
		page.Items = append(page.Items, v)
	}
	if err := rows.Err(); err != nil {
		return ChatTakeoverPage{}, err
	}
	if err := rows.Close(); err != nil {
		return ChatTakeoverPage{}, err
	}
	return page, tx.Commit()
}
