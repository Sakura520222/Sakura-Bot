// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package configstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func setupTestConfigStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	for _, ddl := range []string{
		`CREATE TABLE tenant_configs (
			tenant_id TEXT NOT NULL, namespace TEXT NOT NULL, version INTEGER NOT NULL,
			payload TEXT NOT NULL, updated_by TEXT NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, namespace)
		)`,
		`CREATE TABLE summary_watermarks (
			tenant_id TEXT NOT NULL, channel_key TEXT NOT NULL, telegram_chat_id INTEGER NULL,
			managed_chat_id TEXT NULL, last_summary_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, channel_key)
		)`,
	} {
		if _, err := db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}

	store := NewStore(database.NewScopedDB(db), Options{
		Dialect:  database.DialectSQLite,
		CacheTTL: 5 * time.Minute,
	})
	t.Cleanup(store.Close)
	return store
}

func TestConfigStoreIsolationVersioningAndInvalidation(t *testing.T) {
	store := setupTestConfigStore(t)
	ctxA := tenant.WithContext(context.Background(), tenant.Context{TenantID: database.NewUUIDv7Hex()})
	ctxB := tenant.WithContext(context.Background(), tenant.Context{TenantID: database.NewUUIDv7Hex()})

	// 租户 A 写入 v1。
	e1, err := store.Put(ctxA, NamespaceGuard, map[string]any{"enabled": true}, "adminA", 0)
	if err != nil || e1.Version != 1 {
		t.Fatalf("写入 v1 失败: e=%+v err=%v", e1, err)
	}

	// 租户 B 不可见租户 A 配置。
	if _, err := store.Get(ctxB, NamespaceGuard); !errors.Is(err, ErrConfigNotFound) {
		t.Fatalf("租户 B 不应读取租户 A 配置，实际 err=%v", err)
	}

	// 租户 A 命中缓存读取。
	got, err := store.Get(ctxA, NamespaceGuard)
	if err != nil || got.Version != 1 {
		t.Fatalf("读取失败: got=%+v err=%v", got, err)
	}

	// 乐观锁冲突测试：持旧版本号 v99 写入必须拒绝。
	if _, err := store.Put(ctxA, NamespaceGuard, map[string]any{"enabled": false}, "adminA", 99); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("版本冲突应返回 ErrVersionConflict，实际 %v", err)
	}

	// 持正确版本号 v1 写入升级至 v2，并自动失效 L1 缓存。
	e2, err := store.Put(ctxA, NamespaceGuard, map[string]any{"enabled": false}, "adminA", 1)
	if err != nil || e2.Version != 2 {
		t.Fatalf("升级 v2 失败: e=%+v err=%v", e2, err)
	}
	got2, err := store.Get(ctxA, NamespaceGuard)
	if err != nil || got2.Version != 2 {
		t.Fatalf("缓存失效后应读到 v2: got=%+v err=%v", got2, err)
	}
}

func TestImportLegacyDataDirIdempotent(t *testing.T) {
	store := setupTestConfigStore(t)
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{
		"channels": ["https://t.me/demo"],
		"guard": {"nickname_keywords": ["spam"]},
		"ai": {"model": "deepseek-chat"}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".last_summary_time.json"), []byte(`{
		"-1001234567890": "2026-11-20T12:00:00Z",
		"https://t.me/demo": 1763640000
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".poll_regenerations.json"), []byte(`{"entries":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := tenant.WithContext(context.Background(), tenant.DefaultSelfHostedContext("bootstrap", "zh-CN"))

	rep1, err := ImportLegacyDataDir(ctx, store, dir, true)
	if err != nil {
		t.Fatalf("首次导入失败: %v", err)
	}
	if !rep1.ConfigImported || rep1.WatermarksImported != 2 || !rep1.PollsImported {
		t.Fatalf("首次导入统计异常: %+v", rep1)
	}
	if len(rep1.ArchivedFiles) != 3 {
		t.Fatalf("应生成 3 个归档备份: %+v", rep1.ArchivedFiles)
	}

	// 验证领域切片命名空间已写入。
	guardEntry, err := store.Get(ctx, NamespaceGuard)
	if err != nil {
		t.Fatalf("读取 guard 命名空间失败: %v", err)
	}
	var guardObj map[string]any
	if err := json.Unmarshal(guardEntry.Payload, &guardObj); err != nil || guardObj["guard"] == nil {
		t.Fatalf("guard 载荷不符: %s", string(guardEntry.Payload))
	}

	// 验证水位线读取。
	wm, ok, err := store.GetSummaryWatermark(ctx, "-1001234567890")
	if err != nil || !ok || wm.Year() != 2026 {
		t.Fatalf("水位线读取异常: wm=%v ok=%v err=%v", wm, ok, err)
	}

	// 再次导入必须幂等，不覆盖已有命名空间。
	rep2, err := ImportLegacyDataDir(ctx, store, dir, true)
	if err != nil {
		t.Fatalf("二次幂等导入失败: %v", err)
	}
	if rep2.ConfigImported || rep2.PollsImported {
		t.Fatalf("二次导入不应重复写入 config/polls: %+v", rep2)
	}
}
