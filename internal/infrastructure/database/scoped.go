// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	// ErrTenantPredicateMissing 当 ScopedDB 检测到访问租户表的 SQL 未显式绑定 tenant_id 时返回（Fail-Closed）。
	ErrTenantPredicateMissing = errors.New("ScopedDB 拒绝执行：SQL 缺少 tenant_id 隔离条件")
)

// ScopedDB 是业务层唯一允许持有的租户级数据库句柄（RFC §4.2）。
// 每次执行查询、写入或开启事务前，强制校验 ctx 中存在合法 TenantID，
// 并对 SQL 进行基础 tenant_id 存在性防呆守卫（与 CI 静态 Linter 形成双层防线）。
type ScopedDB struct {
	db *sql.DB
}

// NewScopedDB 包装底层 *sql.DB 为租户作用域数据库句柄。
func NewScopedDB(db *sql.DB) *ScopedDB {
	return &ScopedDB{db: db}
}

// PlatformDB 是显式白名单化的平台级跨租户数据库句柄，
// 仅限平台认证、Webhook 路由解析、数据库迁移与平台运维模块使用。
type PlatformDB struct {
	db *sql.DB
}

// NewPlatformDB 构造显式平台级跨租户数据库句柄。
func NewPlatformDB(db *sql.DB) *PlatformDB {
	return &PlatformDB{db: db}
}

// Raw 返回底层 *sql.DB，仅供白名单平台基础设施使用。
func (p *PlatformDB) Raw() *sql.DB {
	return p.db
}

// Scoped 返回共享同一连接池的租户作用域句柄。
func (p *PlatformDB) Scoped() *ScopedDB {
	return &ScopedDB{db: p.db}
}

// TenantID 提取并强制验证 ctx 中的租户 ID（Fail-Closed）。
func (s *ScopedDB) TenantID(ctx context.Context) (string, error) {
	return tenant.RequireTenantID(ctx)
}

// QueryContext 在校验 TenantContext 与 SQL 隔离守卫后执行只读查询。
func (s *ScopedDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if _, err := tenant.RequireTenantID(ctx); err != nil {
		return nil, err
	}
	if err := checkScopedSQL(query); err != nil {
		return nil, err
	}
	return s.db.QueryContext(ctx, query, args...)
}

// QueryRowContext 在校验 TenantContext 后返回单行结果（若缺失上下文或 SQL 违规，Scan 返回错误）。
func (s *ScopedDB) QueryRowContext(ctx context.Context, query string, args ...any) (*sql.Row, error) {
	if _, err := tenant.RequireTenantID(ctx); err != nil {
		return nil, err
	}
	if err := checkScopedSQL(query); err != nil {
		return nil, err
	}
	return s.db.QueryRowContext(ctx, query, args...), nil
}

// ExecContext 在校验 TenantContext 与 SQL 隔离守卫后执行写入语句。
func (s *ScopedDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if _, err := tenant.RequireTenantID(ctx); err != nil {
		return nil, err
	}
	if err := checkScopedSQL(query); err != nil {
		return nil, err
	}
	return s.db.ExecContext(ctx, query, args...)
}

// BeginTenantTx 开启绑定当前 TenantContext 的事务句柄。
func (s *ScopedDB) BeginTenantTx(ctx context.Context, opts *sql.TxOptions) (*TenantTx, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &TenantTx{
		tx:          tx,
		tenantID:    tc.TenantID,
		communityID: tc.CommunityID,
	}, nil
}

// WithTenantTx 在租户事务中执行回调，自动处理 Commit 与 Rollback。
func (s *ScopedDB) WithTenantTx(ctx context.Context, opts *sql.TxOptions, fn func(tx *TenantTx) error) error {
	tx, err := s.BeginTenantTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // 已提交时回滚无副作用
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// TenantTx 是绑定单个租户作用域的事务包装器。
type TenantTx struct {
	tx          *sql.Tx
	tenantID    string
	communityID string
}

// TenantID 返回本事务绑定的租户 ID。
func (t *TenantTx) TenantID() string { return t.tenantID }

// CommunityID 返回本事务绑定的社区 ID（若无则为空）。
func (t *TenantTx) CommunityID() string { return t.communityID }

// QueryContext 在租户事务内执行查询并校验 tenant_id 守卫。
func (t *TenantTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if err := t.verifyCtx(ctx); err != nil {
		return nil, err
	}
	if err := checkScopedSQL(query); err != nil {
		return nil, err
	}
	return t.tx.QueryContext(ctx, query, args...)
}

// QueryRowContext 在租户事务内执行单行查询并校验 tenant_id 守卫。
func (t *TenantTx) QueryRowContext(ctx context.Context, query string, args ...any) (*sql.Row, error) {
	if err := t.verifyCtx(ctx); err != nil {
		return nil, err
	}
	if err := checkScopedSQL(query); err != nil {
		return nil, err
	}
	return t.tx.QueryRowContext(ctx, query, args...), nil
}

// ExecContext 在租户事务内执行写操作并校验 tenant_id 守卫。
func (t *TenantTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if err := t.verifyCtx(ctx); err != nil {
		return nil, err
	}
	if err := checkScopedSQL(query); err != nil {
		return nil, err
	}
	return t.tx.ExecContext(ctx, query, args...)
}

// Savepoint records a rollback point inside the current tenant transaction.
func (t *TenantTx) Savepoint(ctx context.Context) error {
	if err := t.verifyCtx(ctx); err != nil {
		return err
	}
	_, err := t.tx.ExecContext(ctx, "SAVEPOINT sakura_tenant_checkpoint")
	return err
}

// RollbackToSavepoint undoes work after Savepoint without releasing the transaction.
func (t *TenantTx) RollbackToSavepoint(ctx context.Context) error {
	if err := t.verifyCtx(ctx); err != nil {
		return err
	}
	_, err := t.tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT sakura_tenant_checkpoint")
	return err
}

// Commit 提交事务。
func (t *TenantTx) Commit() error { return t.tx.Commit() }

// Rollback 回滚事务。
func (t *TenantTx) Rollback() error { return t.tx.Rollback() }

func (t *TenantTx) verifyCtx(ctx context.Context) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if tid != t.tenantID {
		return fmt.Errorf("%w: 事务租户 %s 与上下文租户 %s 不一致", tenant.ErrCrossTenantAccess, t.tenantID, tid)
	}
	return nil
}

// checkScopedSQL 对通过 ScopedDB 执行的 SQL 做运行时最小防呆校验：
// 所有 SELECT/INSERT/UPDATE/DELETE 必须显式提及 tenant_id。
func checkScopedSQL(query string) error {
	lower := strings.ToLower(query)
	if !strings.Contains(lower, "tenant_id") {
		return fmt.Errorf("%w: %s", ErrTenantPredicateMissing, truncateSQL(query, 120))
	}
	return nil
}

func truncateSQL(q string, max int) string {
	s := strings.Join(strings.Fields(q), " ")
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
