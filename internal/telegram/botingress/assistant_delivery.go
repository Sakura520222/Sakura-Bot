// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
)

type localDeliveryError struct{ error }
type messageReceipt struct {
	ID int64 `json:"message_id"`
}

// Keep the grant, archive policy, evidence revisions and linked platform role
// stable for the bounded send. Telegram membership itself has no atomic
// compare-and-send operation; the worker queries it immediately beforehand.
func (r *Runtime) sendUnderGrant(ctx context.Context, e entry, reply savedReply, args map[string]any, out *messageReceipt) error {
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if len(reply.refs) == 0 {
		if e.body.Command == assistantPublicAICommand {
			if _, err := r.publicAIPayer(call, e.tenant, e.body); denied(err) {
				return ErrAssistantGrant
			} else if err != nil {
				return localDeliveryError{err}
			}
		}
		return r.api.CallMethod(call, r.token, "sendMessage", args, out)
	}
	tx, err := r.db.Scoped().BeginTenantTx(call, nil)
	if err != nil {
		return localDeliveryError{err}
	}
	defer tx.Rollback()
	if tx.TenantID() != e.tenant {
		return ErrAssistantGrant
	}
	scan := func(query string, args []any, targets ...any) error {
		row, err := tx.QueryRowContext(call, query, args...)
		if err != nil {
			return err
		}
		return row.Scan(targets...)
	}
	suffix := ""
	if r.dialect == database.DialectMySQL {
		suffix = " FOR UPDATE"
	}
	var source, audience, pinnedVersion, actualVersion string
	var sourceChat int64
	query := `SELECT g.source_asset,g.audience,g.channel_version,p.version,s.telegram_chat_id FROM assistant_group_grants g
 JOIN tenants t ON t.id=g.tenant_id AND t.status='active'
 JOIN managed_chats b ON b.id=g.group_asset AND b.tenant_id=g.tenant_id AND b.community_id=g.community_id AND b.enabled=TRUE
 JOIN managed_chats s ON s.id=g.source_asset AND s.tenant_id=g.tenant_id AND s.community_id=g.community_id AND s.enabled=TRUE
 JOIN private_channel_ai_settings p ON p.managed_chat_id=s.id AND p.tenant_id=s.tenant_id AND p.community_id=s.community_id
 JOIN private_knowledge_archives a ON a.managed_chat_id=s.id AND a.tenant_id=s.tenant_id AND a.community_id=s.community_id AND a.enabled=TRUE
 WHERE g.tenant_id=? AND g.community_id=? AND g.group_asset=? AND g.alias_name=? AND g.version=? AND b.telegram_chat_id=?`
	if e.body.Command == "summary" {
		query += " AND g.summary_enabled=TRUE AND p.summary_enabled=TRUE"
	} else {
		query += " AND g.ask_enabled=TRUE AND p.assistant_enabled=TRUE"
	}
	err = scan(query+suffix, []any{e.tenant, e.body.Community, e.body.Asset, e.body.Alias, e.body.GrantVersion, e.body.ChatID},
		&source, &audience, &pinnedVersion, &actualVersion, &sourceChat)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAssistantGrant
	}
	if err != nil {
		return localDeliveryError{err}
	}
	if pinnedVersion != actualVersion {
		return ErrAssistantGrant
	}
	if audience == "admins" || e.body.Command == "summary" || e.body.Destination > 0 {
		var role, local string
		err = scan(`SELECT m.role,COALESCE(g.role,'') FROM user_identities i JOIN platform_users u ON u.id=i.user_id AND u.status='active'
       JOIN tenant_members m ON m.user_id=u.id AND m.tenant_id=? AND m.status='active'
       LEFT JOIN team_community_grants g ON g.user_id=u.id AND g.tenant_id=m.tenant_id AND g.community_id=?
       WHERE i.provider='telegram_oidc' AND i.subject=?`+suffix, []any{e.tenant, e.body.Community, formatID(e.body.User)}, &role, &local)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAssistantGrant
		}
		if err != nil {
			return localDeliveryError{err}
		}
		if role == "community_member" {
			role = local
		}
		perm := rbac.PermAnalyticsRead
		if audience == "admins" || e.body.Command == "summary" {
			perm = rbac.PermCommunityManage
		}
		sub := rbac.Subject{Authenticated: true, TenantID: e.tenant, UserID: formatID(e.body.User), Roles: []string{role}}
		if rbac.Authorize(sub, perm, rbac.Resource{TenantID: e.tenant, CommunityID: e.body.Community}) != nil {
			return ErrAssistantGrant
		}
	}
	sourceGrant := AssistantGrant{Tenant: e.tenant, Community: e.body.Community, Source: source, SourceChat: sourceChat}
	if e.body.Command == "search" {
		if r.assistantIndexGate == nil || reply.indexRevision <= 0 {
			return ErrAssistantGrant
		}
		if err := r.assistantIndexGate(call, tx, sourceGrant, reply.indexRevision); err != nil {
			if denied(err) {
				return ErrAssistantGrant
			}
			return localDeliveryError{err}
		}
	}
	for _, ref := range reply.refs {
		var id int64
		err := scan(`SELECT s.telegram_message_id FROM private_knowledge_sources s JOIN assistant_source_permissions p ON p.tenant_id=s.tenant_id AND p.community_id=s.community_id AND p.managed_chat_id=s.managed_chat_id AND p.telegram_message_id=s.telegram_message_id AND p.revision=s.revision WHERE s.tenant_id=? AND s.community_id=? AND s.managed_chat_id=? AND s.telegram_message_id=? AND s.revision=? AND s.deleted=FALSE AND s.content<>''`+suffix, []any{e.tenant, e.body.Community, source, ref.MessageID, ref.Revision}, &id)
		if errors.Is(err, sql.ErrNoRows) && e.body.Command == "search" {
			err = r.archive.LockIndexHistorySource(call, tx, sourceGrant.channel(), actualVersion, reply.indexRevision, ref)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAssistantGrant
		}
		if err != nil {
			return localDeliveryError{err}
		}
	}
	return r.api.CallMethod(call, r.token, "sendMessage", args, out)
}
