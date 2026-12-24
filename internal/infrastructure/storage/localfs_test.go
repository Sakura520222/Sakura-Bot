// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestLocalFSStorageTenantIsolationAndTraversalGuard(t *testing.T) {
	store, err := NewLocalFSStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctxA := tenant.WithContext(context.Background(), tenant.Context{TenantID: "0000000000007000800000000000000a"})
	ctxB := tenant.WithContext(context.Background(), tenant.Context{TenantID: "0000000000007000800000000000000b"})

	// 1. 缺租户上下文 Fail-Closed。
	if _, err := store.Put(context.Background(), "images", "pic1.jpg", []byte("hi"), "image/jpeg"); !errors.Is(err, tenant.ErrMissingTenantContext) {
		t.Fatalf("缺租户上下文应报错，实际 %v", err)
	}

	// 2. 路径穿越拦截。
	for _, bad := range []string{"../etc/passwd", "a/b", "..", ".hidden/../../x"} {
		if _, err := store.Put(ctxA, "images", bad, []byte("x"), "text/plain"); !errors.Is(err, ErrInvalidObjectPath) {
			t.Fatalf("目录穿越 %q 应被拦截，实际 %v", bad, err)
		}
	}

	// 3. 租户 A 写入对象，租户 B 无法读取或删除。
	meta, err := store.Put(ctxA, "wiki_covers", "cover_1.webp", []byte("webp-bytes"), "image/webp")
	if err != nil {
		t.Fatalf("写入对象失败: %v", err)
	}
	if meta.Key != "tenants/0000000000007000800000000000000a/wiki_covers/cover_1.webp" {
		t.Fatalf("对象前缀不符规范: %q", meta.Key)
	}

	gotA, err := store.Get(ctxA, "wiki_covers", "cover_1.webp")
	if err != nil || string(gotA) != "webp-bytes" {
		t.Fatalf("租户 A 读取失败: %q %v", string(gotA), err)
	}
	if _, err := store.Get(ctxB, "wiki_covers", "cover_1.webp"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("租户 B 不应读取租户 A 对象，实际 %v", err)
	}
	if err := store.Delete(ctxA, "wiki_covers", "cover_1.webp"); err != nil {
		t.Fatalf("租户 A 删除失败: %v", err)
	}
	exists, err := store.Exists(ctxA, "wiki_covers", "cover_1.webp")
	if err != nil || exists {
		t.Fatalf("删除后应不存在: exists=%v err=%v", exists, err)
	}
}
