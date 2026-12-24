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
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func openMemorySQLite(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开内存 SQLite 失败: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestUUIDv7MonotonicAndFormat(t *testing.T) {
	prev := ""
	for i := 0; i < 200; i++ {
		id := NewUUIDv7Hex()
		if !IsValidUUIDHex(id) {
			t.Fatalf("非法 UUIDv7 hex: %q", id)
		}
		if id[12] != '7' {
			t.Fatalf("UUIDv7 版本半字节应为 7，实际 %q", id)
		}
		if prev != "" && id <= prev {
			t.Fatalf("UUIDv7 未保持时间单调递增: prev=%s curr=%s", prev, id)
		}
		prev = id
	}

	formatted := NewUUIDv7()
	if len(formatted) != 36 {
		t.Fatalf("标准 UUID 长度应为 36，实际 %d (%q)", len(formatted), formatted)
	}
	norm, err := NormalizeUUIDHex(formatted)
	if err != nil || !IsValidUUIDHex(norm) {
		t.Fatalf("NormalizeUUIDHex 失败: %v (%q)", err, norm)
	}
}

func TestMigrationRunnerIdempotencyChecksumAndGuards(t *testing.T) {
	// 1. 破坏性 DDL 拦截：DROP TABLE 与 SET SESSION sql_mode = '' 均应拒绝注册。
	if _, err := NewMigrationRunner(Migration{
		Version:      1,
		Name:         "bad_drop",
		UpStatements: []string{"DROP TABLE IF EXISTS legacy"},
	}); !errors.Is(err, ErrDestructiveDDLBlocked) {
		t.Fatalf("应拦截 DROP TABLE，实际 err=%v", err)
	}
	if _, err := NewMigrationRunner(Migration{
		Version:      1,
		Name:         "bad_sql_mode",
		UpStatements: []string{"SET SESSION sql_mode = ''"},
	}); !errors.Is(err, ErrDestructiveDDLBlocked) {
		t.Fatalf("应拦截 SET SESSION sql_mode = ''，实际 err=%v", err)
	}

	// 2. 正常执行 + 幂等跳过 + 校验和漂移检测。
	db := openMemorySQLite(t)
	runner, err := NewMigrationRunner(
		Migration{
			Version:      1,
			Name:         "create_items",
			UpStatements: []string{"CREATE TABLE items (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, name TEXT NOT NULL)"},
		},
		Migration{
			Version:      2,
			Name:         "add_note",
			UpStatements: []string{"ALTER TABLE items ADD COLUMN note TEXT DEFAULT ''"},
		},
	)
	if err != nil {
		t.Fatalf("构造迁移执行器失败: %v", err)
	}
	runner.Dialect = DialectSQLite

	ctx := context.Background()
	r1, err := runner.Apply(ctx, db)
	if err != nil {
		t.Fatalf("首次迁移失败: %v", err)
	}
	if len(r1.Applied) != 2 || len(r1.Skipped) != 0 {
		t.Fatalf("首次迁移统计不符: %+v", r1)
	}

	// 二次执行必须幂等跳过。
	r2, err := runner.Apply(ctx, db)
	if err != nil {
		t.Fatalf("二次幂等迁移失败: %v", err)
	}
	if len(r2.Applied) != 0 || len(r2.Skipped) != 2 {
		t.Fatalf("二次迁移应全部跳过: %+v", r2)
	}

	// 修改已应用迁移内容必须触发校验和漂移错误。
	tampered, err := NewMigrationRunner(Migration{
		Version:      1,
		Name:         "create_items",
		UpStatements: []string{"CREATE TABLE items (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, changed TEXT)"},
	})
	if err != nil {
		t.Fatal(err)
	}
	tampered.Dialect = DialectSQLite
	if _, err := tampered.Apply(ctx, db); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("应检测到校验和漂移，实际 err=%v", err)
	}
}

func TestScopedDBFailClosedAndCrossTenantTxGuard(t *testing.T) {
	db := openMemorySQLite(t)
	if _, err := db.Exec(`CREATE TABLE items (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, val TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	scoped := NewScopedDB(db)
	tenantA := tenant.WithContext(context.Background(), tenant.Context{TenantID: NewUUIDv7Hex()})
	tenantB := tenant.WithContext(context.Background(), tenant.Context{TenantID: NewUUIDv7Hex()})

	// 1. 缺少 TenantContext 必须 Fail-Closed。
	if _, err := scoped.ExecContext(context.Background(), `INSERT INTO items(id, tenant_id, val) VALUES('1', 't', 'v')`); !errors.Is(err, tenant.ErrMissingTenantContext) {
		t.Fatalf("缺租户上下文应拒绝执行，实际 err=%v", err)
	}

	// 2. 缺少 tenant_id 条件的 SQL 必须被运行时守卫拦截。
	if _, err := scoped.QueryContext(tenantA, `SELECT id, val FROM items`); !errors.Is(err, ErrTenantPredicateMissing) {
		t.Fatalf("缺少 tenant_id 的 SQL 应被拦截，实际 err=%v", err)
	}

	// 3. 合法租户写入成功，且跨租户上下文混用同一 TenantTx 必须报错。
	tidA, _ := tenant.RequireTenantID(tenantA)
	err := scoped.WithTenantTx(tenantA, nil, func(tx *TenantTx) error {
		if _, err := tx.ExecContext(tenantA, `INSERT INTO items(id, tenant_id, val) VALUES(?, ?, ?)`, "i1", tidA, "ok"); err != nil {
			return err
		}
		// 模拟误用 tenantB 上下文操作 tenantA 事务。
		_, crossErr := tx.QueryContext(tenantB, `SELECT id FROM items WHERE tenant_id = ?`, tidA)
		if !errors.Is(crossErr, tenant.ErrCrossTenantAccess) {
			t.Fatalf("跨租户复用事务应返回 ErrCrossTenantAccess，实际 %v", crossErr)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("租户事务失败: %v", err)
	}
}
