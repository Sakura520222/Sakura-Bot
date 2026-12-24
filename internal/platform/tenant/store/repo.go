// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	// ErrNotFound 表示在当前租户作用域内未找到目标资源（不暴露跨租户存在性）。
	ErrNotFound = errors.New("资源不存在")
	// ErrChatAlreadyBound 表示目标 telegram_chat_id 已被其他社区/租户绑定（防抢注保护）。
	ErrChatAlreadyBound = errors.New("该 Telegram 频道/群组已归属其他社区，禁止重复绑定")
)

// Repository 提供 Tenant / Community / ManagedChat 的强隔离仓储操作。
// 租户域读写全部走 ScopedDB，平台级唯一防抢注校验与租户注册走显式 PlatformDB。
type Repository struct {
	scoped   *database.ScopedDB
	platform *database.PlatformDB
}

// NewRepository 构造租户域仓储。
func NewRepository(platformDB *database.PlatformDB) *Repository {
	return &Repository{
		scoped:   platformDB.Scoped(),
		platform: platformDB,
	}
}

// CreateTenant 创建新租户并初始化其默认社区（平台控制面操作）。
func (r *Repository) CreateTenant(ctx context.Context, slug, name, defaultLocale, timezone string) (*tenant.Tenant, *tenant.Community, error) {
	slug = strings.ToLower(strings.TrimSpace(slug))
	name = strings.TrimSpace(name)
	if slug == "" || name == "" {
		return nil, nil, errors.New("租户 slug 与名称不能为空")
	}
	if strings.TrimSpace(defaultLocale) == "" {
		defaultLocale = "zh-CN"
	}
	if strings.TrimSpace(timezone) == "" {
		timezone = "UTC"
	}

	now := time.Now().UTC()
	t := &tenant.Tenant{
		ID:            database.NewUUIDv7Hex(),
		Slug:          slug,
		Name:          name,
		Status:        tenant.TenantStatusActive,
		DefaultLocale: defaultLocale,
		Timezone:      timezone,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	c := &tenant.Community{
		ID:              database.NewUUIDv7Hex(),
		TenantID:        t.ID,
		Slug:            "default",
		Name:            name,
		Locale:          defaultLocale,
		AdminSyncPolicy: tenant.AdminSyncModerator,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	tx, err := r.platform.Raw().BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	nowStr := now.Format("2006-01-02 15:04:05.000000")
	//nolint:tenantsql // 平台控制面创建租户记录
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO tenants (id, slug, name, status, default_locale, timezone, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Slug, t.Name, string(t.Status), t.DefaultLocale, t.Timezone, nowStr, nowStr,
	); err != nil {
		return nil, nil, fmt.Errorf("创建租户失败: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO communities (id, tenant_id, slug, name, locale, telegram_admin_sync_policy, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.TenantID, c.Slug, c.Name, c.Locale, string(c.AdminSyncPolicy), nowStr, nowStr,
	); err != nil {
		return nil, nil, fmt.Errorf("初始化默认社区失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return t, c, nil
}

// DefaultCommunityID resolves the community in the authenticated tenant's namespace.
func (r *Repository) DefaultCommunityID(ctx context.Context) (string, error) {
	tenantID, err := r.scoped.TenantID(ctx)
	if err != nil {
		return "", err
	}
	row, err := r.scoped.QueryRowContext(ctx, `SELECT id FROM communities WHERE tenant_id=? AND slug='default'`, tenantID)
	if err != nil {
		return "", err
	}
	var id string
	err = row.Scan(&id)
	return id, err
}

// ListCommunities 仅列出当前 TenantContext 所属租户下的社区。
func (r *Repository) ListCommunities(ctx context.Context) ([]tenant.Community, error) {
	tenantID, err := r.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	query := `SELECT c.id,c.tenant_id,c.slug,c.name,c.locale,c.telegram_admin_sync_policy FROM communities c WHERE c.tenant_id=?`
	args := []any{tenantID}
	if tc, _ := tenant.FromContext(ctx); tc.HasRole(tenant.RoleCommunityMember) {
		query += ` AND EXISTS (SELECT 1 FROM team_community_grants g WHERE g.tenant_id=c.tenant_id AND g.community_id=c.id AND g.user_id=?)`
		args = append(args, tc.ActorID)
	}
	rows, err := r.scoped.QueryContext(ctx, query+" ORDER BY c.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []tenant.Community
	for rows.Next() {
		var c tenant.Community
		var policy string
		if err := rows.Scan(&c.ID, &c.TenantID, &c.Slug, &c.Name, &c.Locale, &policy); err != nil {
			return nil, err
		}
		c.AdminSyncPolicy = tenant.AdminSyncPolicy(policy)
		out = append(out, c)
	}
	return out, rows.Err()
}

// BindManagedChat 将规范化 telegram_chat_id 绑定到当前租户的指定社区。
// 若该 telegram_chat_id 已归属其他租户或社区，触发防抢注拒绝（ErrChatAlreadyBound）。
func (r *Repository) BindManagedChat(ctx context.Context, communityID string, rawChatID int64, chatType tenant.ChatType, title, username string) (*tenant.ManagedChat, error) {
	tenantID, err := r.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	canonicalID, err := tenant.ToCanonicalChannelID(rawChatID)
	if err != nil {
		return nil, err
	}
	if chatType == "" {
		chatType = tenant.InferChatType(canonicalID)
	}

	mc := newManagedChat(tenantID, communityID, canonicalID, chatType, title, username)
	if err := insertManagedChat(ctx, r.scoped, mc); err != nil {
		return nil, err
	}
	return mc, nil
}

func newManagedChat(tenantID, communityID string, chatID int64, chatType tenant.ChatType, title, username string) *tenant.ManagedChat {
	now := time.Now().UTC()
	return &tenant.ManagedChat{
		ID:             database.NewUUIDv7Hex(),
		TenantID:       tenantID,
		CommunityID:    communityID,
		TelegramChatID: chatID,
		ChatType:       chatType,
		Title:          strings.TrimSpace(title),
		Username:       tenant.ExtractUsernameAlias(username),
		Enabled:        true,
		VerifiedAt:     now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
}

func insertManagedChat(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, mc *tenant.ManagedChat) error {
	now := mc.CreatedAt.Format(dbTimeLayout)
	var unameArg any
	if mc.Username != "" {
		unameArg = mc.Username
	}
	res, err := db.ExecContext(ctx,
		`INSERT INTO managed_chats (id, tenant_id, community_id, telegram_chat_id, chat_type, title, username, enabled, verified_at, created_at, updated_at)
		 SELECT ?, c.tenant_id, c.id, ?, ?, ?, ?, ?, ?, ?, ?
		 FROM communities c WHERE c.tenant_id = ? AND c.id = ?`,
		mc.ID, mc.TelegramChatID, string(mc.ChatType), mc.Title, unameArg, mc.Enabled, now, now, now,
		mc.TenantID, mc.CommunityID,
	)
	if isDuplicateKey(err) {
		return ErrChatAlreadyBound
	}
	if err != nil {
		return fmt.Errorf("绑定受管 Chat 失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return ErrNotFound
	}
	return err
}

func isDuplicateKey(err error) bool {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == 1062
	}
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) &&
		(sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE || sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY)
}

// GetManagedChat 按 ID 在当前租户作用域内查询受管 Chat；跨租户查询一律返回 ErrNotFound。
func (r *Repository) GetManagedChat(ctx context.Context, managedChatID string) (*tenant.ManagedChat, error) {
	tenantID, err := r.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	row, err := r.scoped.QueryRowContext(ctx,
		`SELECT id, tenant_id, community_id, telegram_chat_id, chat_type, title, COALESCE(username, ''), enabled
		 FROM managed_chats WHERE id = ? AND tenant_id = ?`,
		managedChatID, tenantID,
	)
	if err != nil {
		return nil, err
	}
	var mc tenant.ManagedChat
	var ct string
	if err := row.Scan(&mc.ID, &mc.TenantID, &mc.CommunityID, &mc.TelegramChatID, &ct, &mc.Title, &mc.Username, &mc.Enabled); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	mc.ChatType = tenant.ChatType(ct)
	return &mc, nil
}

// RemoveManagedChat releases the community binding. The Telegram membership and
// the independently configured legacy features have their own lifecycle.
func (r *Repository) RemoveManagedChat(ctx context.Context, communityID, managedChatID string) error {
	tenantID, err := r.scoped.TenantID(ctx)
	if err != nil {
		return err
	}
	result, err := r.scoped.ExecContext(ctx,
		`DELETE FROM managed_chats WHERE tenant_id = ? AND community_id = ? AND id = ?`,
		tenantID, communityID, managedChatID,
	)
	if err != nil {
		return err
	}
	deleted, err := result.RowsAffected()
	if err == nil && deleted == 0 {
		return ErrNotFound
	}
	return err
}

// ListManagedChats 仅返回当前租户拥有的受管 Chat 列表。
func (r *Repository) ListManagedChats(ctx context.Context) ([]tenant.ManagedChat, error) {
	return r.listManagedChats(ctx, "")
}

func (r *Repository) ListCommunityChats(ctx context.Context, communityID string) ([]tenant.ManagedChat, error) {
	if communityID == "" {
		return nil, ErrNotFound
	}
	return r.listManagedChats(ctx, communityID)
}

func (r *Repository) listManagedChats(ctx context.Context, communityID string) ([]tenant.ManagedChat, error) {
	tenantID, err := r.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	query := `SELECT id,tenant_id,community_id,telegram_chat_id,chat_type,title,COALESCE(username,''),enabled FROM managed_chats WHERE tenant_id=?`
	args := []any{tenantID}
	if communityID != "" {
		query += " AND community_id=?"
		args = append(args, communityID)
	}
	if tc, _ := tenant.FromContext(ctx); tc.HasRole(tenant.RoleCommunityMember) {
		query += ` AND EXISTS (SELECT 1 FROM team_community_grants g WHERE g.tenant_id=managed_chats.tenant_id AND g.community_id=managed_chats.community_id AND g.user_id=?)`
		args = append(args, tc.ActorID)
	}
	rows, err := r.scoped.QueryContext(ctx, query+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []tenant.ManagedChat
	for rows.Next() {
		var mc tenant.ManagedChat
		var ct string
		if err := rows.Scan(&mc.ID, &mc.TenantID, &mc.CommunityID, &mc.TelegramChatID, &ct, &mc.Title, &mc.Username, &mc.Enabled); err != nil {
			return nil, err
		}
		mc.ChatType = tenant.ChatType(ct)
		out = append(out, mc)
	}
	return out, rows.Err()
}

// ResolveChatOwner 供平台级 Webhook / Bot 路由层按规范 telegram_chat_id 解析归属租户与社区。
func (r *Repository) ResolveChatOwner(ctx context.Context, rawChatID int64) (*tenant.ManagedChat, error) {
	canonicalID, err := tenant.ToCanonicalChannelID(rawChatID)
	if err != nil {
		return nil, err
	}
	var mc tenant.ManagedChat
	var ct string
	//nolint:tenantsql // 平台级入站事件路由解析（RFC §4.2 PlatformDB 白名单）
	err = r.platform.Raw().QueryRowContext(ctx,
		`SELECT id, tenant_id, community_id, telegram_chat_id, chat_type, title, COALESCE(username, ''), (enabled AND EXISTS (SELECT 1 FROM tenants t WHERE t.id=managed_chats.tenant_id AND t.status='active'))
		 FROM managed_chats WHERE telegram_chat_id = ?`,
		canonicalID,
	).Scan(&mc.ID, &mc.TenantID, &mc.CommunityID, &mc.TelegramChatID, &ct, &mc.Title, &mc.Username, &mc.Enabled)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	mc.ChatType = tenant.ChatType(ct)
	return &mc, nil
}

// BoundCustomBot reads the executor chosen when the current tenant bound the asset.
// The association is retained when its credentials are temporarily unavailable.
func (r *Repository) BoundCustomBot(ctx context.Context, asset string) (string, error) {
	tid, err := r.scoped.TenantID(ctx)
	if err != nil {
		return "", err
	}
	row, err := r.scoped.QueryRowContext(ctx, `SELECT account_id FROM custom_bot_chat_bindings WHERE tenant_id=? AND managed_chat_id=?`, tid, asset)
	if err != nil {
		return "", err
	}
	var id string
	err = row.Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
