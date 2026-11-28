// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package lifecycle

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/redis/go-redis/v9"
)

func TestMySQLTenantErasureWaitsForRedisRouting(t *testing.T) {
	uri := os.Getenv("SAKURA_TEST_REDIS_URL")
	if uri == "" {
		t.Skip("SAKURA_TEST_REDIS_URL not configured")
	}
	options, err := redis.ParseURL(uri)
	if err != nil {
		t.Fatal(err)
	}
	options.MaxRetries = -1
	cache := redis.NewClient(options)
	defer cache.Close()

	db := openLifecycleMySQL(t)
	owner, retired, _ := lifecycleTenant(t, db, "retired-routing")
	_, active, _ := lifecycleTenant(t, db, "active-routing")
	s := New(database.NewPlatformDB(db), database.DialectMySQL, nil, "", nil, "")
	ctx := t.Context()
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	sharedBot, retiredBot, activeBot := now.UnixNano(), now.UnixNano()+1, now.UnixNano()+2
	for _, route := range []struct {
		tid string
		bot int64
	}{{retired, retiredBot}, {active, activeBot}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO tenant_custom_bots
			(id,tenant_id,bot_id,username,display_name,generation,status,credential,updated_at)
			VALUES(?,?,?,?,'Fixture bot',1,'active',JSON_OBJECT('fixture','ciphertext'),CURRENT_TIMESTAMP(6))`,
			database.NewUUIDv7Hex(), route.tid, route.bot, "fixture_bot"); err != nil {
			t.Fatal(err)
		}
	}
	retiredKeys := []string{sharedcache.TelegramRateKey(sharedBot, "tenant:"+retired),
		sharedcache.TelegramRateKey(retiredBot, "account"), sharedcache.TelegramRateKey(retiredBot, "chat:-9")}
	activeKeys := []string{sharedcache.TelegramRateKey(sharedBot, "account"),
		sharedcache.TelegramRateKey(sharedBot, "tenant:"+active), sharedcache.TelegramRateKey(activeBot, "account")}
	keys := append(slices.Clone(retiredKeys), activeKeys...)
	defer func() {
		_ = cache.Unlink(context.Background(), append(keys, sharedcache.TelegramErasureFence(sharedBot, retired),
			sharedcache.TelegramErasureFence(retiredBot, retired))...).Err()
	}()
	for _, key := range keys {
		if err := cache.HSet(ctx, key, "n", 1).Err(); err != nil {
			t.Fatal(err)
		}
	}
	unavailable := true
	s.UseTelegramCacheEraser(func(ctx context.Context, tid string, bots []int64) error {
		if scope, ok := tenant.FromContext(ctx); !ok || tid != retired || scope.TenantID != retired {
			t.Fatalf("unexpected Redis erasure scope: %q", tid)
		}
		if !slices.Equal(bots, []int64{retiredBot}) {
			t.Fatalf("unexpected Custom Bot ownership: %v", bots)
		}
		if unavailable {
			return errors.New("fixture cache unavailable")
		}
		return sharedcache.EraseTelegramRouting(ctx, cache, tid, []int64{sharedBot}, bots)
	})
	if err := s.Schedule(owner, retired); err != nil {
		t.Fatal(err)
	}
	now = now.Add(Cooling + time.Second)
	if ok, err := s.Step(ctx); err != nil || !ok {
		t.Fatalf("cooling transition: %v %v", ok, err)
	}
	if ok, err := s.Step(ctx); !ok || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("cache outage did not pause erasure: %v %v", ok, err)
	}
	var phase, reason string
	if err := db.QueryRowContext(ctx, "SELECT phase,reason_code FROM tenant_erasure_jobs WHERE tenant_id=?", retired).Scan(&phase, &reason); err != nil {
		t.Fatal(err)
	}
	var mapping int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tenant_custom_bots WHERE tenant_id=? AND bot_id=?", retired, retiredBot).Scan(&mapping); err != nil {
		t.Fatal(err)
	}
	if phase != "sql" || reason != "storage_unavailable" || mapping != 1 {
		t.Fatalf("custom account mapping was released too early: phase=%s reason=%s mapping=%d", phase, reason, mapping)
	}

	unavailable = false
	now = now.Add(time.Minute + time.Second)
	for range 5 {
		if ok, err := s.Step(ctx); err != nil || !ok {
			t.Fatalf("resumed erasure: %v %v", ok, err)
		}
		var exists bool
		if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tenants WHERE id=?)", retired).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			break
		}
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tenants WHERE id=?", retired).Scan(&mapping); err != nil || mapping != 0 {
		t.Fatalf("tenant remains after cache recovery: %d %v", mapping, err)
	}
	if n, err := cache.Exists(ctx, retiredKeys...).Result(); err != nil || n != 0 {
		t.Fatalf("Redis routing residue = %d, %v", n, err)
	}
	if n, err := cache.Exists(ctx, activeKeys...).Result(); err != nil || n != int64(len(activeKeys)) {
		t.Fatalf("active Redis state changed: %d, %v", n, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tenant_custom_bots WHERE tenant_id=? AND bot_id=?", active, activeBot).Scan(&mapping); err != nil || mapping != 1 {
		t.Fatalf("another tenant's Custom Bot mapping changed: %d, %v", mapping, err)
	}
}
