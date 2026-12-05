// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package wiki

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/gotd/td/constant"
)

// NewHostedHTTPRuntime prepares all schema work on the lock connection. Even a
// single-connection pool can bootstrap; simultaneous Web replicas serialize.
func NewHostedHTTPRuntime(ctx context.Context, s *Store, cfg *config.Config, after ...func(context.Context, *sql.Conn) error) (*Runtime, error) {
	if s == nil || s.DB == nil {
		return nil, ErrOriginalTaskUnavailable
	}
	conn, e := s.DB.Conn(ctx)
	if e != nil {
		return nil, e
	}
	defer conn.Close()
	const key = "CONCAT('original-wiki-schema-',LEFT(SHA2(DATABASE(),256),40))"
	var acquired int
	if e = conn.QueryRowContext(ctx, "SELECT GET_LOCK("+key+",60)").Scan(&acquired); e != nil {
		return nil, e
	}
	if acquired != 1 {
		return nil, errors.New("original Wiki schema initialization timed out")
	}
	defer func() {
		release, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_, _ = conn.ExecContext(release, "SELECT RELEASE_LOCK("+key+")")
	}()
	if e = s.initializeSchema(ctx, conn); e != nil {
		return nil, e
	}
	for _, step := range after {
		if e := step(ctx, conn); e != nil {
			return nil, e
		}
	}
	s.hostedOriginal = true
	r := NewRuntime(s, cfg, nil)
	r.hostedHTTP = true
	r.Community.enqueueNotification = func(ctx context.Context, tx *sql.Tx, cid, pid string) error {
		if cfg == nil {
			return nil
		}
		for _, recipient := range cfg.AdminIDs() {
			if recipient > 0 {
				if _, e := enqueueOriginal(ctx, tx, "notify", cid, pid, "", recipient); e != nil {
					return e
				}
			}
		}
		return nil
	}
	r.ready = true
	return r, nil
}
func (r *Runtime) IsHostedHTTP() bool { return r != nil && r.hostedHTTP }

// NewHostedPublicReader uses the original hosted ownership rules on a database
// initialized by the main service. It only opens the read path.
func NewHostedPublicReader(db *sql.DB) *PublicReader {
	store := NewStore(db)
	store.hostedOriginal = true
	return NewPublicReader(store)
}

// scope is appended to predicates that already check publication, evidence,
// visibility expiration and snapshots. It constrains the original Wiki without
// creating or transferring managed assets on an anonymous read.
func (s *Store) originalScope(alias string) string {
	if s == nil || !s.hostedOriginal {
		return ""
	}
	return " AND " + originalScopeSQL(alias)
}
func originalScopeSQL(a string) string {
	// wiki_channels.id stores a positive MTProto channel ID. Guard the cast
	// against malformed legacy values before computing the marked Telegram ID.
	raw := "(CASE WHEN " + a + ".id REGEXP '^[1-9][0-9]{0,12}$' THEN CAST(" + a + ".id AS SIGNED) END)"
	marked := fmt.Sprintf("(%d - %s)", tenant.TelegramChannelIDBase, raw)
	validID := fmt.Sprintf("(%[1]s BETWEEN 1 AND %[2]d OR %[1]s BETWEEN %[3]d AND %[4]d)", raw, constant.MaxTDLibChannelID, constant.MinMTProtoMonoforumID, constant.MaxMTProtoMonoforumID)
	currentAsset := "wm.enabled=TRUE AND wm.chat_type='channel' AND EXISTS (SELECT 1 FROM communities wc WHERE wc.id=wm.community_id AND wc.tenant_id=wm.tenant_id)"
	return a + ".tenant_id='" + tenant.DefaultTenantID + "' AND EXISTS (SELECT 1 FROM tenants wt WHERE wt.id=" + a + ".tenant_id AND wt.status='active') AND " + validID + " AND ((" +
		a + ".managed_chat_id IS NOT NULL AND " + a + ".telegram_chat_id=" + marked +
		" AND EXISTS (SELECT 1 FROM managed_chats wm WHERE wm.tenant_id=" + a + ".tenant_id AND wm.id=" + a + ".managed_chat_id AND wm.telegram_chat_id=" + a + ".telegram_chat_id AND " + currentAsset + ")) OR (" +
		// Older installations may have a canonical ID but have never bound
		// a managed asset. A migration receipt survives a cleared asset field.
		a + ".managed_chat_id IS NULL AND (" + a + ".telegram_chat_id IS NULL OR " + a + ".telegram_chat_id=" + marked + ")" +
		" AND NOT EXISTS (SELECT 1 FROM channel_backfill_writes wb WHERE wb.tenant_id=" + a + ".tenant_id AND wb.source_table='wiki_channels' AND wb.row_hash=UNHEX(SHA2(" + a + ".id,256)) AND wb.written_asset IS NOT NULL)" +
		" AND NOT EXISTS (SELECT 1 FROM managed_chats wm WHERE NOT (wm.tenant_id=" + a + ".tenant_id AND " + currentAsset + ") AND wm.telegram_chat_id=" + marked + ")))"
}

// OriginalHostedChannelEnabled applies the original Wiki's live ownership
// gate to callers resolving a numeric Telegram channel for legacy operations.
func OriginalHostedChannelEnabled(ctx context.Context, db *sql.DB, channelID string) (bool, error) {
	cid, err := CanonicalChannelID(channelID)
	if err != nil {
		return false, nil
	}
	var one int
	err = db.QueryRowContext(ctx, "SELECT 1 FROM wiki_channels c WHERE c.id=? AND c.enabled=TRUE AND "+originalScopeSQL("c"), cid).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
func (r *Runtime) originalChannel(ctx context.Context, cid string) bool {
	if cid == "" {
		return false
	}
	var one int
	e := r.Store.DB.QueryRowContext(ctx, "SELECT 1 FROM wiki_channels c WHERE c.id=? AND "+originalScopeSQL("c"), cid).Scan(&one)
	return e == nil
}
func (r *Runtime) CanReviewOriginal(ctx context.Context, proposal string) bool {
	if !r.IsHostedHTTP() {
		return true
	}
	var cid string
	e := r.Store.DB.QueryRowContext(ctx, `SELECT channel_id FROM wiki_edit_proposals WHERE id=?`, proposal).Scan(&cid)
	return e == nil && r.originalChannel(ctx, cid)
}

var ErrOriginalTaskUnavailable = errors.New("原 Wiki 后台任务暂不可用")
