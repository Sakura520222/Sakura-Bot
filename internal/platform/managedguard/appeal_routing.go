// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package managedguard

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const ManagedAppealStartPrefix = "managed_appeal_"

// ResolveAppealAsset only identifies the owner of an opaque asset link. The
// receiver must still check the current Bot binding and live member status.
func ResolveAppealAsset(ctx context.Context, db *database.PlatformDB, assetID string) (*tenant.ManagedChat, error) {
	if !appealID.MatchString(assetID) {
		return nil, nil
	}
	var c tenant.ManagedChat
	//nolint:tenantsql // Platform ingress resolves ownership before establishing tenant scope.
	err := db.Raw().QueryRowContext(ctx, `SELECT c.id,c.tenant_id,c.community_id,c.telegram_chat_id,c.title
		FROM managed_chats c JOIN tenants t ON t.id=c.tenant_id AND t.status='active'
		WHERE c.id=? AND c.enabled=TRUE AND c.chat_type='supergroup'`, assetID).
		Scan(&c.ID, &c.TenantID, &c.CommunityID, &c.TelegramChatID, &c.Title)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.ChatType, c.Enabled = tenant.ChatTypeSupergroup, true
	return &c, nil
}

// ResolveAppealPrompt routes a private reply by its authenticated Bot and user.
func ResolveAppealPrompt(ctx context.Context, db *database.PlatformDB, botID, userID, promptID int64) (*tenant.ManagedChat, string, error) {
	if botID <= 0 || userID <= 0 || promptID <= 0 {
		return nil, "", nil
	}
	var c tenant.ManagedChat
	var id string
	//nolint:tenantsql // Platform ingress resolves a Bot/user/prompt tuple before tenant scope exists.
	err := db.Raw().QueryRowContext(ctx, `SELECT c.id,c.tenant_id,c.community_id,c.telegram_chat_id,c.title,a.id
		FROM managed_guard_appeals a
		JOIN managed_chats c ON c.id=a.managed_chat_id AND c.tenant_id=a.tenant_id AND c.community_id=a.community_id
		JOIN tenants t ON t.id=c.tenant_id AND t.status='active'
		WHERE a.bot_id=? AND a.user_id=? AND a.prompt_id=? AND a.active_key=1
		AND a.status IN ('draft','need_info') AND c.enabled=TRUE AND c.chat_type='supergroup'`, botID, userID, promptID).
		Scan(&c.ID, &c.TenantID, &c.CommunityID, &c.TelegramChatID, &c.Title, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	c.ChatType, c.Enabled = tenant.ChatTypeSupergroup, true
	return &c, id, nil
}

// ResolveAppealPromptOwner identifies a recorded prompt, even after it expires.
// Ownership lets ingress keep private replies in the appeal flow and grants no right to submit evidence.
func ResolveAppealPromptOwner(ctx context.Context, db *database.PlatformDB, botID, userID, promptID int64) (*tenant.ManagedChat, error) {
	if botID <= 0 || userID <= 0 || promptID <= 0 {
		return nil, nil
	}
	var c tenant.ManagedChat
	//nolint:tenantsql // Platform ingress resolves the Bot/user/prompt tuple before tenant scope exists.
	err := db.Raw().QueryRowContext(ctx, `SELECT c.id,c.tenant_id,c.community_id,c.telegram_chat_id,c.chat_type,c.enabled
		FROM managed_guard_appeal_prompts p
		JOIN managed_chats c ON c.id=p.managed_chat_id AND c.tenant_id=p.tenant_id AND c.community_id=p.community_id
		WHERE p.bot_id=? AND p.user_id=? AND p.prompt_id=?`, botID, userID, promptID).
		Scan(&c.ID, &c.TenantID, &c.CommunityID, &c.TelegramChatID, &c.ChatType, &c.Enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

type DueAppealReview struct {
	TenantID, CommunityID, AssetID, AppealID, ReviewID string
	BotID                                              int64
}

// DueAppealReviews enumerates work only. Every claim and decision must return
// to the specific tenant and asset using the leased Store methods.
func DueAppealReviews(ctx context.Context, db *database.PlatformDB, limit int) ([]DueAppealReview, error) {
	//nolint:tenantsql // A platform worker discovers jobs before creating the scoped execution context.
	rows, err := db.Raw().QueryContext(ctx, `SELECT r.tenant_id,r.community_id,r.managed_chat_id,r.appeal_id,r.id,r.bot_id
		FROM managed_guard_appeal_reviews r
		JOIN tenants t ON t.id=r.tenant_id AND t.status='active'
		JOIN managed_chats c ON c.id=r.managed_chat_id AND c.tenant_id=r.tenant_id AND c.community_id=r.community_id
		WHERE r.status='pending' AND r.available_at<=? AND c.enabled=TRUE AND c.chat_type='supergroup'
		ORDER BY r.available_at,r.id LIMIT ?`, time.Now().UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DueAppealReview
	for rows.Next() {
		var item DueAppealReview
		if err := rows.Scan(&item.TenantID, &item.CommunityID, &item.AssetID, &item.AppealID, &item.ReviewID, &item.BotID); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// LinkedTelegramActor reads a current, linked Telegram identity in a tenant.
// The caller still checks the per-community role and Telegram permissions.
func LinkedTelegramActor(ctx context.Context, q reader, actor string) (int64, error) {
	return linkedTelegramActor(ctx, q, actor, "")
}

// LockLinkedTelegramActor holds the current identity and membership through a review.
func LockLinkedTelegramActor(ctx context.Context, tx *database.TenantTx, actor string, dialect database.Dialect) (int64, error) {
	lock := ""
	if dialect == database.DialectMySQL {
		lock = " FOR SHARE"
	}
	return linkedTelegramActor(ctx, tx, actor, lock)
}

func linkedTelegramActor(ctx context.Context, q reader, actor, lock string) (int64, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return 0, err
	}
	if actor != tc.ActorID || !appealID.MatchString(actor) {
		return 0, nil
	}
	row, err := q.QueryRowContext(ctx, `SELECT i.subject FROM tenant_members m
		JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
		JOIN platform_users u ON u.id=m.user_id AND u.status='active'
		JOIN user_identities i ON i.user_id=m.user_id AND i.provider=?
		WHERE m.tenant_id=? AND m.user_id=? AND m.status='active'`+lock, identity.ProviderTelegramOIDC, tc.TenantID, actor)
	if err != nil {
		return 0, err
	}
	var subject string
	if err := row.Scan(&subject); errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	id, err := strconv.ParseInt(subject, 10, 64)
	if err != nil || id <= 0 {
		return 0, nil
	}
	return id, nil
}
