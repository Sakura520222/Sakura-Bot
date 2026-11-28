// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package sharedcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

var ErrTenantRoutingCleared = errors.New("tenant Telegram routing has been retired")

// The fence outlives a Telegram inbox item. It stores only the hashed scope
// and expiry state while in-flight work or a rolling worker can still retry.
const telegramErasureTTL = 25 * time.Hour

func telegramPrefix(botID int64) string {
	return "sakura:telegram:{" + strconv.FormatInt(botID, 10) + "}:"
}

func telegramDigest(key string) string {
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:16])
}

func TelegramRateKey(botID int64, key string) string {
	return telegramPrefix(botID) + telegramDigest(key)
}

func TelegramErasureFence(botID int64, tenantID string) string {
	return telegramPrefix(botID) + "erased:" + telegramDigest(tenantID)
}

// EraseTelegramRouting removes the tenant's shared-account buckets and the
// dedicated buckets of its custom accounts. Bot and chat caps on a shared
// account are transport-wide and retain their original expiry.
func EraseTelegramRouting(ctx context.Context, c *redis.Client, tid string, shared, custom []int64) error {
	if tid == "" {
		return errors.New("missing tenant for Telegram routing erasure")
	}
	seen := make(map[int64]bool, len(shared)+len(custom))
	for _, id := range shared {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		_, err := c.TxPipelined(ctx, func(p redis.Pipeliner) error {
			p.Set(ctx, TelegramErasureFence(id, tid), "cleared", telegramErasureTTL)
			p.Unlink(ctx, TelegramRateKey(id, "tenant:"+tid))
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, id := range custom {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		if err := eraseCustomTelegram(ctx, c, id, tid); err != nil {
			return err
		}
	}
	return nil
}

func eraseCustomTelegram(ctx context.Context, c *redis.Client, id int64, tid string) error {
	fence := TelegramErasureFence(id, tid)
	state, err := c.Get(ctx, fence).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	if state == "cleared" {
		return c.Expire(ctx, fence, telegramErasureTTL).Err()
	}
	if err := c.Set(ctx, fence, "clearing", telegramErasureTTL).Err(); err != nil {
		return err
	}
	prefix := telegramPrefix(id)
	var cursor uint64
	for {
		keys, next, err := c.Scan(ctx, cursor, prefix+"*", 128).Result()
		if err != nil {
			return err
		}
		var buckets []string
		for _, key := range keys {
			suffix, ok := strings.CutPrefix(key, prefix)
			if ok && len(suffix) == 32 {
				if _, err := hex.DecodeString(suffix); err == nil {
					buckets = append(buckets, key)
				}
			}
		}
		for len(buckets) != 0 {
			n := min(128, len(buckets))
			if err := c.Unlink(ctx, buckets[:n]...).Err(); err != nil {
				return err
			}
			buckets = buckets[n:]
		}
		if next == 0 {
			return c.Set(ctx, fence, "cleared", telegramErasureTTL).Err()
		}
		cursor = next
	}
}
