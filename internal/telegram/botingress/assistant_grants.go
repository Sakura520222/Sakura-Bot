// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"database/sql"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/go-telegram/bot/models"
	"regexp"
	"strconv"
	"time"
)

var ErrAssistantGrant = errors.New("assistant grant unavailable")
var ErrAssistantConflict = errors.New("assistant grant changed")
var aliasRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

type AssistantGrant struct {
	GrantedAt      int64                  `json:"updated_at"`
	Alias          string                 `json:"alias"`
	Version        string                 `json:"version"`
	Source         string                 `json:"source_asset"`
	SourceTitle    string                 `json:"source_title"`
	Audience       string                 `json:"audience"`
	Ask            bool                   `json:"ask"`
	Summary        bool                   `json:"summary"`
	ChannelVersion string                 `json:"channel_version"`
	PriceVersion   string                 `json:"price_version"`
	Current        bool                   `json:"current"`
	Tenant         string                 `json:"-"`
	Community      string                 `json:"-"`
	Group          string                 `json:"-"`
	GroupChat      int64                  `json:"-"`
	SourceChat     int64                  `json:"-"`
	Locale         string                 `json:"-"`
	Policy         tenant.AdminSyncPolicy `json:"-"`
}

func (g AssistantGrant) channel() tenant.ManagedChat {
	return tenant.ManagedChat{TenantID: g.Tenant, CommunityID: g.Community, ID: g.Source, TelegramChatID: g.SourceChat, ChatType: tenant.ChatTypeChannel, Enabled: true}
}

const grantsSQL = `SELECT g.alias_name,g.version,g.source_asset,c.title,g.audience,g.ask_enabled,g.summary_enabled,g.channel_version,g.price_version,
 (a.enabled=TRUE AND (g.ask_enabled=FALSE OR p.assistant_enabled=TRUE) AND (g.summary_enabled=FALSE OR p.summary_enabled=TRUE)),
 p.version,p.credential_id,(SELECT mp.price_version FROM model_prices mp WHERE mp.provider='platform' AND mp.model=p.model AND mp.active=TRUE ORDER BY mp.created_at DESC,mp.id DESC LIMIT 1),
 g.tenant_id,g.community_id,g.group_asset,b.telegram_chat_id,c.telegram_chat_id,co.locale,co.telegram_admin_sync_policy,g.updated_at
 FROM assistant_group_grants g JOIN managed_chats b ON b.tenant_id=g.tenant_id AND b.community_id=g.community_id AND b.id=g.group_asset AND b.chat_type IN ('group','supergroup') AND b.enabled=TRUE
 JOIN managed_chats c ON c.tenant_id=g.tenant_id AND c.community_id=g.community_id AND c.id=g.source_asset AND c.chat_type='channel' AND c.enabled=TRUE
 JOIN communities co ON co.tenant_id=g.tenant_id AND co.id=g.community_id JOIN tenants t ON t.id=g.tenant_id AND t.status='active'
 LEFT JOIN private_channel_ai_settings p ON p.tenant_id=c.tenant_id AND p.community_id=c.community_id AND p.managed_chat_id=c.id
 LEFT JOIN private_knowledge_archives a ON a.tenant_id=c.tenant_id AND a.community_id=c.community_id AND a.managed_chat_id=c.id `

func (r *Runtime) AssistantGrants(ctx context.Context, group tenant.ManagedChat) ([]AssistantGrant, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	if tid != group.TenantID {
		return nil, tenant.ErrCrossTenantAccess
	}
	rows, err := r.db.Scoped().QueryContext(ctx, grantsSQL+" WHERE g.tenant_id=? AND g.community_id=? AND g.group_asset=? ORDER BY g.alias_name", tid, group.CommunityID, group.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AssistantGrant{}
	for rows.Next() {
		var g AssistantGrant
		var current sql.NullBool
		var policyVersion, credential, activePrice sql.NullString
		if err = rows.Scan(&g.Alias, &g.Version, &g.Source, &g.SourceTitle, &g.Audience, &g.Ask, &g.Summary, &g.ChannelVersion, &g.PriceVersion, &current, &policyVersion, &credential, &activePrice, &g.Tenant, &g.Community, &g.Group, &g.GroupChat, &g.SourceChat, &g.Locale, &g.Policy, &g.GrantedAt); err != nil {
			return nil, err
		}
		// Versions are opaque tokens. Use the same byte-exact comparison as
		// billing, including when the grant and pricing tables use different collations.
		g.Current = current.Valid && current.Bool && policyVersion.Valid && policyVersion.String == g.ChannelVersion &&
			(credential.String != "" || activePrice.Valid && activePrice.String == g.PriceVersion)
		out = append(out, g)
	}
	return out, rows.Err()
}
func (r *Runtime) SaveAssistantGrant(ctx context.Context, group tenant.ManagedChat, g AssistantGrant, remove bool) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	if !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) || tc.TenantID != group.TenantID {
		return tenant.ErrCrossTenantAccess
	}
	if !aliasRE.MatchString(g.Alias) || !remove && ((!g.Ask && !g.Summary) || (g.Audience != "members" && g.Audience != "admins") || len(g.PriceVersion) > 40) {
		return ErrAssistantGrant
	}
	return r.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		lock := ""
		if r.dialect == database.DialectMySQL {
			lock = " FOR UPDATE"
		}
		row, err := tx.QueryRowContext(ctx, `SELECT m.id FROM managed_chats m JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
	 JOIN tenant_members tm ON tm.tenant_id=m.tenant_id AND tm.user_id=? AND tm.status='active' AND tm.role IN ('tenant_owner','tenant_admin')
	 JOIN platform_users u ON u.id=tm.user_id AND u.status='active'
     WHERE m.tenant_id=? AND m.community_id=? AND m.id=? AND m.telegram_chat_id=? AND m.enabled=TRUE AND m.chat_type IN ('group','supergroup')`+lock, tc.ActorID, tc.TenantID, group.CommunityID, group.ID, group.TelegramChatID)
		if err != nil {
			return err
		}
		var id string
		if err = row.Scan(&id); errors.Is(err, sql.ErrNoRows) {
			return ErrAssistantGrant
		} else if err != nil {
			return err
		}
		row, err = tx.QueryRowContext(ctx, `SELECT version FROM assistant_group_grants WHERE tenant_id=? AND community_id=? AND group_asset=? AND alias_name=?`, tc.TenantID, group.CommunityID, group.ID, g.Alias)
		if err != nil {
			return err
		}
		var prev string
		err = row.Scan(&prev)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if prev != g.Version {
			return ErrAssistantConflict
		}
		if remove {
			if prev == "" {
				return ErrAssistantGrant
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM assistant_group_grants WHERE tenant_id=? AND community_id=? AND group_asset=? AND alias_name=? AND version=?`, tc.TenantID, group.CommunityID, group.ID, g.Alias, g.Version)
			return err
		}
		row, err = tx.QueryRowContext(ctx, `SELECT p.version,p.assistant_enabled,p.summary_enabled,p.credential_id FROM private_channel_ai_settings p JOIN managed_chats c
       ON c.id=p.managed_chat_id AND c.tenant_id=p.tenant_id AND c.community_id=p.community_id AND c.chat_type='channel' AND c.enabled=TRUE
       JOIN private_knowledge_archives a ON a.tenant_id=c.tenant_id AND a.community_id=c.community_id AND a.managed_chat_id=c.id AND a.enabled=TRUE
       WHERE p.tenant_id=? AND p.community_id=? AND p.managed_chat_id=?`+lock, tc.TenantID, group.CommunityID, g.Source)
		if err != nil {
			return err
		}
		var version, cred string
		var ask, summary bool
		if err = row.Scan(&version, &ask, &summary, &cred); errors.Is(err, sql.ErrNoRows) {
			return ErrAssistantGrant
		} else if err != nil {
			return err
		}
		if version != g.ChannelVersion || g.Ask && !ask || g.Summary && !summary || cred == "" && g.PriceVersion == "" {
			return ErrAssistantConflict
		}
		next := database.NewUUIDv7Hex()
		if prev == "" {
			row, err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM assistant_group_grants WHERE tenant_id=? AND group_asset=? AND (source_asset=? OR alias_name=?)`, tc.TenantID, group.ID, g.Source, g.Alias)
			if err != nil {
				return err
			}
			var n int
			if err = row.Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return ErrAssistantConflict
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO assistant_group_grants (tenant_id,community_id,group_asset,source_asset,alias_name,version,channel_version,audience,ask_enabled,summary_enabled,price_version,updated_by,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, tc.TenantID, group.CommunityID, group.ID, g.Source, g.Alias, next, g.ChannelVersion, g.Audience, g.Ask, g.Summary, g.PriceVersion, tc.ActorID, r.now().Unix())
		} else {
			// An alias cannot silently move to another channel. Revoke and recreate it.
			res, err := tx.ExecContext(ctx, `UPDATE assistant_group_grants SET version=?,channel_version=?,audience=?,ask_enabled=?,summary_enabled=?,price_version=?,updated_by=?,updated_at=? WHERE tenant_id=? AND community_id=? AND group_asset=? AND alias_name=? AND source_asset=? AND version=?`, next, g.ChannelVersion, g.Audience, g.Ask, g.Summary, g.PriceVersion, tc.ActorID, r.now().Unix(), tc.TenantID, group.CommunityID, group.ID, g.Alias, g.Source, prev)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return ErrAssistantConflict
			}
		}
		return err
	})
}
func (r *Runtime) linkedActor(ctx context.Context, tid, cid string, actor int64) (*rbac.Subject, error) {
	row, err := r.db.Scoped().QueryRowContext(tenant.WithContext(ctx, tenant.Context{TenantID: tid}), `SELECT u.id,m.role,COALESCE(g.role,'')
   FROM user_identities i JOIN platform_users u ON u.id=i.user_id AND u.status='active'
   JOIN tenant_members m ON m.user_id=u.id AND m.tenant_id=? AND m.status='active'
   LEFT JOIN team_community_grants g ON g.tenant_id=m.tenant_id AND g.user_id=u.id AND g.community_id=?
   WHERE i.provider='telegram_oidc' AND i.subject=?`, tid, cid, formatID(actor))
	if err != nil {
		return nil, err
	}
	var id, role, local string
	if err = row.Scan(&id, &role, &local); errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	roles := []string{role}
	if role == tenant.RoleCommunityMember && local != "" {
		roles = append(roles, local)
	}
	return &rbac.Subject{UserID: id, TenantID: tid, Roles: roles, Authenticated: true}, nil
}

type fixedMember struct{ status rbac.TelegramMemberStatus }

func (r *Runtime) CheckAssistantGroup(ctx context.Context, id int64) error {
	member, err := r.api.GetChatMember(ctx, r.token, id, r.botID)
	if err != nil {
		return err
	}
	right, ok := memberRights(member, r.botID)
	if !ok || !right.IsAdmin() {
		return rbac.ErrForbidden
	}
	return nil
}
func (f fixedMember) GetChatMember(context.Context, int64, int64) (rbac.TelegramMemberStatus, error) {
	return f.status, nil
}

func memberRights(m *models.ChatMember, id int64) (rbac.TelegramMemberStatus, bool) {
	if m == nil {
		return rbac.TelegramMemberStatus{}, false
	}
	out := rbac.TelegramMemberStatus{Status: string(m.Type)}
	switch m.Type {
	case models.ChatMemberTypeOwner:
		if m.Owner == nil || m.Owner.User == nil || m.Owner.User.ID != id {
			return out, false
		}
	case models.ChatMemberTypeAdministrator:
		a := m.Administrator
		if a == nil || a.User.ID != id {
			return out, false
		}
		out.CanRestrictMembers = a.CanRestrictMembers
		out.CanManageChat = a.CanManageChat
		out.CanDeleteMessages = a.CanDeleteMessages
		out.CanPromoteMembers = a.CanPromoteMembers
	case models.ChatMemberTypeMember:
		if m.Member == nil || m.Member.User == nil || m.Member.User.ID != id {
			return out, false
		}
	case models.ChatMemberTypeRestricted:
		if m.Restricted == nil || !m.Restricted.IsMember || m.Restricted.User == nil || m.Restricted.User.ID != id {
			return out, false
		}
	default:
		return out, false
	}
	return out, true
}
func (r *Runtime) liveMember(ctx context.Context, group, actor int64) (rbac.TelegramMemberStatus, error) {
	// Telegram guarantees getChatMember for other users only when this bot is an administrator.
	me, err := r.api.GetChatMember(ctx, r.token, group, r.botID)
	if rejected(err) {
		return rbac.TelegramMemberStatus{}, rbac.ErrForbidden
	}
	if err != nil {
		return rbac.TelegramMemberStatus{}, err
	}
	self, ok := memberRights(me, r.botID)
	if !ok || !self.IsAdmin() {
		return self, rbac.ErrForbidden
	}
	person, err := r.api.GetChatMember(ctx, r.token, group, actor)
	if rejected(err) {
		return self, rbac.ErrForbidden
	}
	if err != nil {
		return self, err
	}
	rights, ok := memberRights(person, actor)
	if !ok {
		return rights, rbac.ErrForbidden
	}
	return rights, nil
}
func (r *Runtime) liveAdmin(ctx context.Context, tid, cid string, chat, user int64, policy tenant.AdminSyncPolicy, right rbac.TelegramMemberStatus, perm rbac.Permission) (*rbac.Subject, error) {
	linked, err := r.linkedActor(ctx, tid, cid, user)
	if err != nil {
		return nil, err
	}
	// The snapshot was obtained for this specific operation; do not reuse it after a role change.
	check := rbac.NewTelegramPermissionResolver(fixedMember{right}, time.Second)
	err = check.AuthorizeInChat(ctx, policy, rbac.Resource{TenantID: tid, CommunityID: cid}, chat, rbac.TelegramActor{UserID: user, LinkedSubject: linked}, perm)
	return linked, err
}
func formatID(id int64) string { return strconv.FormatInt(id, 10) }
