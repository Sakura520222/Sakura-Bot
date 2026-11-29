// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

// OriginalUserBotID identifies the in-place service's connected account in the
// existing rule collector column. Hosted account IDs are generated UUIDv7.
const OriginalUserBotID = "00000000000000000000000000000010"

type ExternalSource struct {
	ID       string `json:"id"`
	ChatID   int64  `json:"telegram_chat_id"`
	Username string `json:"username"`
	Title    string `json:"title"`
	UserBot  string `json:"userbot_id,omitempty"`
	Edge     string `json:"edge_device_id,omitempty"`
}

const sourceJoins = `
 LEFT JOIN managed_chats src ON src.id=r.source_asset AND src.tenant_id=r.tenant_id AND src.community_id=r.community_id
 LEFT JOIN external_source_chats ext ON ext.id=r.external_source AND ext.tenant_id=r.tenant_id AND ext.community_id=r.community_id`

const usableSource = `(
 (src.enabled=TRUE AND src.chat_type='channel' AND r.external_source IS NULL AND r.source_userbot IS NULL AND r.source_edge IS NULL)
 OR (r.source_asset IS NULL AND ext.telegram_chat_id IS NOT NULL AND
    ((r.source_userbot<>'' AND r.source_edge IS NULL) OR (r.source_edge<>'' AND r.source_userbot IS NULL)))
)`

var externalHandle = regexp.MustCompile(`(?i)^(?:@|https://t\.me/)?([a-z][a-z0-9_]{0,31})/?$`)

func PublicChannelUsername(ref string) string {
	m := externalHandle.FindStringSubmatch(strings.TrimSpace(ref))
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1])
}

func validExternal(e ExternalSource) bool {
	kind, id := mtproto.ParseMarkedPeerID(e.ChatID)
	return kind == mtproto.PeerKindChannel && id > 0 && (e.UserBot != "") != (e.Edge != "") &&
		e.Username != "" && PublicChannelUsername(e.Username) == e.Username
}

func (r Rule) ExternalNative() bool { return r.External != nil && r.Mode == "native" }

func (s *Store) externalCollector(ctx context.Context, tx *database.TenantTx, tenantID string, source *ExternalSource, owner string) (bool, error) {
	if source.Edge == "" {
		return s.externalAccount(ctx, tx, tenantID, source.UserBot, owner)
	}
	row, err := tx.QueryRowContext(ctx, `SELECT d.id FROM edge_relay_devices d WHERE d.tenant_id=? AND d.id=?
 AND (?='' OR d.owner_id=?) AND d.state='active' AND d.expires_ms>? AND `+tenantstore.EdgeLiveOwnerSQL+s.lockSuffix(),
		tenantID, source.Edge, owner, owner, s.now().UnixMilli())
	if err != nil {
		return false, err
	}
	var id string
	if err = row.Scan(&id); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) CheckCollectorDevice(ctx context.Context, device string) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil || device == "" {
		return ErrMissing
	}
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		allowed, err := s.externalCollector(ctx, tx, tc.TenantID, &ExternalSource{Edge: device}, tc.ActorID)
		if err == nil && !allowed {
			return ErrMissing
		}
		return err
	})
}

func (s *Store) externalAccount(ctx context.Context, tx *database.TenantTx, tenantID, accountID, owner string) (bool, error) {
	if accountID == OriginalUserBotID {
		return tenantID == tenant.DefaultTenantID && s.originalUserBot != nil && s.originalUserBot(), nil
	}
	id, err := s.externalAccountIdentity(ctx, tx, tenantID, accountID, owner)
	return id > 0, err
}

func (s *Store) externalAccountIdentity(ctx context.Context, tx *database.TenantTx, tenantID, accountID, owner string) (int64, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT a.telegram_user_id FROM tenant_userbots a
 WHERE a.tenant_id=? AND a.id=? AND (?='' OR a.owner_id=?) AND a.state='ready' AND `+
		tenantstore.AuthorizedUserBotOwnerSQL+s.lockSuffix(), tenantID, accountID, owner, owner)
	if err != nil {
		return 0, err
	}
	var id int64
	err = row.Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func (s *Store) CheckCollectorAccount(ctx context.Context, accountID string) error {
	if accountID == OriginalUserBotID {
		tc, err := tenant.RequireContext(ctx)
		if err != nil || tc.TenantID != tenant.DefaultTenantID || s.originalUserBot == nil || !s.originalUserBot() {
			return ErrMissing
		}
		return nil
	}
	_, err := s.CollectorTelegramID(ctx, accountID)
	return err
}

func (s *Store) CollectorTelegramID(ctx context.Context, accountID string) (int64, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		var err error
		id, err = s.externalAccountIdentity(ctx, tx, tc.TenantID, accountID, tc.ActorID)
		if err == nil && id <= 0 {
			return ErrMissing
		}
		return err
	})
	return id, err
}

func (s *Store) saveExternalSource(ctx context.Context, tx *database.TenantTx, tc tenant.Context, community string, e *ExternalSource) error {
	allowed, err := s.externalCollector(ctx, tx, tc.TenantID, e, tc.ActorID)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrMissing
	}
	key := strconv.FormatInt(e.ChatID, 10)
	row, err := tx.QueryRowContext(ctx, `SELECT id FROM external_source_chats
 WHERE tenant_id=? AND community_id=? AND source_ref=? AND telegram_chat_id=?`, tc.TenantID, community, key, e.ChatID)
	if err != nil {
		return err
	}
	switch err = row.Scan(&e.ID); {
	case errors.Is(err, sql.ErrNoRows):
		e.ID = database.NewUUIDv7Hex()
		_, err = tx.ExecContext(ctx, `INSERT INTO external_source_chats(id,tenant_id,community_id,telegram_chat_id,username,source_ref,title)
 VALUES(?,?,?,?,?,?,?)`, e.ID, tc.TenantID, community, e.ChatID, e.Username, key, e.Title)
	case err == nil:
		_, err = tx.ExecContext(ctx, `UPDATE external_source_chats SET username=?,title=?
 WHERE tenant_id=? AND community_id=? AND id=?`, e.Username, e.Title, tc.TenantID, community, e.ID)
	}
	return err
}

// GuardCollected fences each Telegram read to the exact rule and source lease.
func (s *Store) GuardCollected(ctx context.Context, work ReconciliationWork) error {
	r := work.Rule
	if r.External == nil || work.Side != ReconcileSource {
		return ErrConflict
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: r.Tenant, CommunityID: r.Community})
	row, err := s.scoped.QueryRowContext(ctx, `SELECT r.id FROM forwarding_rules r
 JOIN forward_reconciliation f ON f.tenant_id=r.tenant_id AND f.community_id=r.community_id AND f.rule_id=r.id
 JOIN managed_chats t ON t.tenant_id=r.tenant_id AND t.community_id=r.community_id AND t.id=r.target_asset AND t.enabled=TRUE AND t.chat_type='channel'
 WHERE r.tenant_id=? AND r.community_id=? AND r.id=? AND r.revision=? AND r.external_source=? AND r.source_userbot=? AND r.enabled=TRUE
 AND f.side='source' AND f.bot_id=? AND f.lease_id=? AND f.lease_until>?`,
		r.Tenant, r.Community, r.ID, r.Revision, r.External.ID, r.External.UserBot, work.BotID, work.lease, s.now().UnixMilli())
	if err != nil {
		return err
	}
	var id string
	if err = row.Scan(&id); errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	return err
}
