// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"maps"
	"math"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
	"github.com/redis/go-redis/v9"
)

func redisSendRuntimes(t *testing.T) (*Runtime, *Runtime) {
	t.Helper()
	uri := os.Getenv("SAKURA_TEST_REDIS_URL")
	if uri == "" {
		t.Skip("SAKURA_TEST_REDIS_URL not configured")
	}
	opts, err := redis.ParseURL(uri)
	if err != nil {
		t.Fatal(err)
	}
	opts.MaxRetries = -1
	one, two := redis.NewClient(opts), redis.NewClient(opts)
	t.Cleanup(func() {
		_ = one.Close()
		_ = two.Close()
	})
	var random [4]byte
	if _, err = rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	// Above Telegram's real ID range. Only the keys of this synthetic bot are removed.
	id := int64(1<<62) + int64(binary.BigEndian.Uint32(random[:]))
	a, b := &Runtime{account: "assistant", botID: id, now: time.Now}, &Runtime{account: "assistant", botID: id, now: time.Now}
	a.UseRedis(one)
	b.UseRedis(two)
	return a, b
}

func TestRedisTenantErasureFencesLateSends(t *testing.T) {
	shared, replica := redisSendRuntimes(t)
	ctx := t.Context()
	c := shared.redisClient
	const retired, active = "retired", "active"
	custom := &Runtime{customOwner: retired, botID: shared.botID + 1<<32, redisClient: c, now: time.Now}
	sharedGlobal := shared.redisBucket("account")
	sharedActive := shared.redisBucket("tenant:" + active)
	sharedRetired := shared.redisBucket("tenant:" + retired)
	sharedChat := shared.redisBucket("chat:-9")
	activeChat := shared.redisBucket("chat:-10")
	sharedFence := sharedcache.TelegramErasureFence(shared.botID, retired)
	customFence := sharedcache.TelegramErasureFence(custom.botID, retired)
	previousFence := sharedcache.TelegramErasureFence(custom.botID, "previous-owner")
	private := []string{custom.redisBucket("account"), custom.redisBucket("tenant:" + retired),
		custom.redisBucket("flood-observation"), custom.redisBucket("chat:-11")}
	for i := range 280 {
		private = append(private, custom.redisBucket("chat:"+formatID(-1000-int64(i))))
	}
	t.Cleanup(func() {
		keys := append(slices.Clone(private), sharedGlobal, sharedActive, sharedRetired, sharedChat, activeChat,
			sharedFence, customFence, previousFence, custom.redisBucket("tenant:"+active))
		_ = c.Unlink(context.Background(), keys...).Err()
	})
	for _, route := range []struct {
		runtime *Runtime
		tenant  string
		chat    int64
	}{{shared, retired, -9}, {shared, active, -10}, {custom, retired, -11}} {
		if wait, err := route.runtime.reserveSend(ctx, route.tenant, route.chat, ratelimit.PrioritySafety, 1); err != nil || wait != 0 {
			t.Fatalf("initial reserve = %v, %v", wait, err)
		}
	}
	for _, key := range private[4:] {
		if err := c.HSet(ctx, key, "n", 1).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Set(ctx, previousFence, "cleared", time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	before, err := c.HGetAll(ctx, sharedGlobal).Result()
	if err != nil || len(before) == 0 {
		t.Fatalf("shared global state = %v, %v", before, err)
	}
	erase := func() {
		t.Helper()
		if err := sharedcache.EraseTelegramRouting(ctx, c, retired, []int64{shared.botID}, []int64{custom.botID, shared.botID}); err != nil {
			t.Fatal(err)
		}
	}
	erase()
	if n, err := c.Exists(ctx, append(slices.Clone(private), sharedRetired)...).Result(); err != nil || n != 0 {
		t.Fatalf("retired buckets = %d, %v", n, err)
	}
	if n, err := c.Exists(ctx, sharedActive, sharedChat, previousFence).Result(); err != nil || n != 3 {
		t.Fatalf("unrelated Redis state lost: %d, %v", n, err)
	}
	if after, err := c.HGetAll(ctx, sharedGlobal).Result(); err != nil || !maps.Equal(before, after) {
		t.Fatalf("shared global state changed: %v, %v", after, err)
	}
	for _, r := range []*Runtime{replica, custom} {
		if _, err := r.reserveSend(ctx, retired, -11, ratelimit.PrioritySafety, 1); !errors.Is(err, sharedcache.ErrTenantRoutingCleared) {
			t.Fatalf("late reserve did not honor erasure: %v", err)
		}
	}
	if err := custom.floodWait(ctx, -11, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Exists(ctx, private...).Result(); err != nil || n != 0 {
		t.Fatalf("late FloodWait restored private state: %d, %v", n, err)
	}
	rebound := &Runtime{customOwner: active, botID: custom.botID, redisClient: c, now: time.Now}
	if wait, err := rebound.reserveSend(ctx, active, -11, ratelimit.PrioritySafety, 1); err != nil || wait != 0 {
		t.Fatalf("another tenant could not use the rebound bot: %v, %v", wait, err)
	}
	erase()
	if n, err := c.Exists(ctx, rebound.redisBucket("tenant:"+active)).Result(); err != nil || n != 1 {
		t.Fatalf("erasure retry cleared a rebound account: %d, %v", n, err)
	}
}

func TestRedisTelegramFairLimits(t *testing.T) {
	a, b := redisSendRuntimes(t)
	raw := []string{"account", "nonurgent", "background", "flood-observation", "tenant:hot", "tenant:quiet", "chat:-9", "chat:-10", "chat:-11"}
	for n := range 96 {
		raw = append(raw, "chat:"+formatID(-1000-int64(n)))
	}
	defer func() {
		keys := []string{}
		for _, v := range raw {
			keys = append(keys, a.redisBucket(v))
		}
		_ = a.redisClient.Del(context.Background(), keys...).Err()
	}()
	var allowed, failures atomic.Int32
	var wg sync.WaitGroup
	start := time.Now()
	for n := range 96 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime := a
			if n%2 != 0 {
				runtime = b
			}
			wait, err := runtime.reserveSend(t.Context(), "hot", -1000-int64(n), ratelimit.PriorityBackground, 1)
			if err != nil {
				failures.Add(1)
			} else if wait == 0 {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	ceiling := 5 + int(math.Ceil(time.Since(start).Seconds()*4.2))
	if failures.Load() != 0 || allowed.Load() == 0 || int(allowed.Load()) > ceiling {
		t.Fatalf("cross-client burst %d/96 over %s; errors %d", allowed.Load(), time.Since(start), failures.Load())
	}
	if delay, err := b.reserveSend(t.Context(), "quiet", -9, ratelimit.PrioritySafety, 1); err != nil || delay != 0 {
		t.Fatal("quiet tenant blocked", delay, err)
	}
	if err := a.floodWait(t.Context(), -9, time.Minute); err != nil {
		t.Fatal(err)
	}
	if delay, err := b.reserveSend(t.Context(), "quiet", -10, ratelimit.PriorityInteractive, 1); err != nil || delay != 0 {
		t.Fatal("one chat 429 penalized peer", delay, err)
	}
	if delay, err := b.reserveSend(t.Context(), "quiet", -9, ratelimit.PriorityInteractive, 1); err != nil || delay < 50*time.Second {
		t.Fatal("lost 429 across replicas", delay, err)
	}
	if err := b.floodWait(t.Context(), -10, time.Minute); err != nil {
		t.Fatal(err)
	}
	if delay, err := a.reserveSend(t.Context(), "quiet", -11, ratelimit.PrioritySafety, 1); err != nil || delay < 50*time.Second {
		t.Fatal("repeated 429 not applied bot-wide", delay, err)
	}
	t.Logf("two clients: %d/96 concurrent background requests admitted in %s, quiet tenant's safety operation immediate", allowed.Load(), time.Since(start))
}

func TestRedisTelegramPriorityUnderSustainedLoad(t *testing.T) {
	a, b := redisSendRuntimes(t)
	const (
		hotTenants = 12
		chatSlots  = 16
		probeCount = 24
	)
	keys := []string{a.redisBucket("account"), a.redisBucket("nonurgent"), a.redisBucket("background"), a.redisBucket("tenant:quiet")}
	for i := range hotTenants {
		keys = append(keys, a.redisBucket("tenant:hot-"+formatID(int64(i))))
		for slot := range chatSlots {
			keys = append(keys, a.redisBucket("chat:"+formatID(-1000-int64(i*chatSlots+slot))))
		}
	}
	for i := range probeCount {
		keys = append(keys, a.redisBucket("chat:"+formatID(-5000-int64(i))))
	}
	t.Cleanup(func() { _ = a.redisClient.Del(context.Background(), keys...).Err() })

	type stats struct{ admitted, delayed, errors int }
	load := make([]stats, hotTenants)
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	testStart := time.Now()
	for i := range hotTenants {
		workers.Go(func() {
			runtime := a
			if i%2 != 0 {
				runtime = b
			}
			priority := ratelimit.PriorityAI
			if i < hotTenants/2 {
				priority = ratelimit.PriorityBackground
			}
			tenantID := "hot-" + formatID(int64(i))
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for request := 0; ; request++ {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
				chatID := -1000 - int64(i*chatSlots+request%chatSlots)
				delay, err := runtime.reserveSend(ctx, tenantID, chatID, priority, 1)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					load[i].errors++
				} else if delay > 0 {
					load[i].delayed++
				} else {
					load[i].admitted++
				}
			}
		})
	}

	probe := time.NewTicker(500 * time.Millisecond)
	defer probe.Stop()
	latencies := make([]time.Duration, 0, probeCount)
	for i := range probeCount {
		<-probe.C
		priority := ratelimit.PrioritySafety
		if i%2 != 0 {
			priority = ratelimit.PriorityInteractive
		}
		start := time.Now()
		delay, err := b.reserveSend(ctx, "quiet", -5000-int64(i), priority, 1)
		latencies = append(latencies, time.Since(start))
		if err != nil || delay != 0 {
			t.Fatalf("quiet tenant priority %d under sustained load: delay=%s err=%v", priority, delay, err)
		}
	}
	cancel()
	workers.Wait()
	elapsed := time.Since(testStart)
	cfg := ratelimit.DefaultConfig()
	ceiling := func(rate, burst float64) int {
		return int(burst) + int(math.Ceil(rate*elapsed.Seconds()))
	}
	var lowPriority, background, delayed int
	for i, s := range load {
		if s.errors != 0 || s.admitted > ceiling(cfg.GlobalRatePerSec*cfg.TenantFairShareRatio, cfg.TenantBurst-1) {
			t.Fatalf("tenant %d exceeded its send allowance or could not reserve: %+v", i, s)
		}
		lowPriority += s.admitted
		delayed += s.delayed
		if i < hotTenants/2 {
			background += s.admitted
		}
	}
	share := 1 - cfg.SafetyReserveRatio
	if background == 0 || lowPriority <= background || delayed <= lowPriority ||
		lowPriority < int(cfg.GlobalRatePerSec*share*elapsed.Seconds()*.8) ||
		background > ceiling(cfg.GlobalRatePerSec*.5, math.Floor(cfg.GlobalBurst*.5)) ||
		lowPriority > ceiling(cfg.GlobalRatePerSec*share, math.Floor(cfg.GlobalBurst*share)) {
		t.Fatalf("unexpected sustained counts: background=%d low_priority=%d delayed=%d elapsed=%s", background, lowPriority, delayed, elapsed)
	}
	slices.Sort(latencies)
	t.Logf("%s, P2/P3 admitted=%d (P3=%d) delayed=%d, P0/P1 admitted=%d/%d p95=%s",
		elapsed, lowPriority, background, delayed, len(latencies), probeCount, latencies[(95*len(latencies)+99)/100-1])
}

func TestRedisUnavailableFailsClosed(t *testing.T) {
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 20 * time.Millisecond})
	defer c.Close()
	r := &Runtime{account: "assistant", botID: 1, now: time.Now}
	r.UseRedis(c)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := r.reserveSend(ctx, "t", -1, ratelimit.PriorityInteractive, 1); err == nil {
		t.Fatal("sent while configured shared limiter was unavailable")
	}
}
