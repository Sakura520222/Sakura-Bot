// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func openTestSessionStore(t *testing.T) *Store {
	t.Helper()
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	_, err = raw.Exec(`
		CREATE TABLE interactive_sessions (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			actor_id INTEGER NOT NULL,
			session_kind TEXT NOT NULL,
			state_key TEXT NOT NULL,
			payload TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			UNIQUE(tenant_id, session_kind, actor_id, state_key)
		);
	`)
	if err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	return NewStore(database.NewScopedDB(raw), database.DialectSQLite)
}

func TestSessionStoreTenantIsolationAndAtomicConsume(t *testing.T) {
	store := openTestSessionStore(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	store.nowFn = func() time.Time { return now }

	ctxA := tenant.WithContext(context.Background(), tenant.Context{TenantID: "0000000000007000800000000000000a"})
	ctxB := tenant.WithContext(context.Background(), tenant.Context{TenantID: "0000000000007000800000000000000b"})

	if _, err := store.Put(ctxA, KindSubmissionFSM, 999, "step", map[string]string{"state": "awaiting_body"}, 5*time.Minute); err != nil {
		t.Fatalf("Put 失败: %v", err)
	}

	// 跨租户不可见。
	if _, err := store.Get(ctxB, KindSubmissionFSM, 999, "step"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Tenant B 不得读取 Tenant A 的交互会话，got=%v", err)
	}

	// 同租户可读取并一次消费成功，第二次消费报 ErrNotFound（防重放）。
	rec, err := store.Consume(ctxA, KindSubmissionFSM, 999, "step")
	if err != nil {
		t.Fatalf("首次 Consume 失败: %v", err)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Payload, &body); err != nil || body["state"] != "awaiting_body" {
		t.Fatalf("载荷不匹配: %s", string(rec.Payload))
	}
	if _, err := store.Consume(ctxA, KindSubmissionFSM, 999, "step"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复 Consume 必须被拒绝，got=%v", err)
	}

	// 过期自动失效。
	if _, err := store.Put(ctxA, KindImageContext, 999, "img1", map[string]string{"id": "1"}, time.Minute); err != nil {
		t.Fatalf("Put 失败: %v", err)
	}
	store.nowFn = func() time.Time { return now.Add(2 * time.Minute) }
	if _, err := store.Get(ctxA, KindImageContext, 999, "img1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("过期会话应返回 ErrNotFound，got=%v", err)
	}
}
