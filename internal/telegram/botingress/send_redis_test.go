// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
	"github.com/redis/go-redis/v9"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRedisTelegramFairLimits(t *testing.T) {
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
	defer one.Close()
	defer two.Close()
	var random [4]byte
	if _, err = rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	// Above Telegram's real ID range. Only the keys of this synthetic bot are removed.
	id := int64(1<<62) + int64(binary.BigEndian.Uint32(random[:]))
	a, b := &Runtime{account: "assistant", botID: id, now: time.Now}, &Runtime{account: "assistant", botID: id, now: time.Now}
	a.UseRedis(one)
	b.UseRedis(two)
	raw := []string{"account", "nonurgent", "background", "flood-observation", "tenant:hot", "tenant:quiet", "chat:-9", "chat:-10", "chat:-11"}
	for n := range 96 {
		raw = append(raw, "chat:"+formatID(-1000-int64(n)))
	}
	defer func() {
		keys := []string{}
		for _, v := range raw {
			keys = append(keys, a.redisBucket(v))
		}
		_ = one.Del(context.Background(), keys...).Err()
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
