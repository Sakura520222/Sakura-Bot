// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"math"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/redis/go-redis/v9"
)

// Keys for one Telegram bot share a Redis Cluster hash tag. Raw tenant and chat
// identifiers are not placed in Redis. The configured store fails closed.
func (r *Runtime) UseRedis(c *redis.Client)        { r.redisClient = c }
func (m *CustomAccounts) UseRedis(c *redis.Client) { m.redisClient = c }
func (r *Runtime) redisBucket(key string) string {
	return sharedcache.TelegramRateKey(r.botID, key)
}

var reserveScript = redis.NewScript(`
if redis.call("EXISTS",KEYS[#KEYS])==1 then return -1 end
local stamp=redis.call("TIME")
local now=tonumber(stamp[1])*1000+math.floor(tonumber(stamp[2])/1000)
local units=tonumber(ARGV[1])
local nexts={}
for i=1,#KEYS-1 do
 local key=KEYS[i]
 local old=redis.call("HMGET",key,"n","c")
 local next=tonumber(old[1]) or 0
 local cooldown=tonumber(old[2]) or 0
 local step=tonumber(ARGV[2*i])
 local burst=tonumber(ARGV[2*i+1])
 local allowed=math.max(cooldown,next-(burst-math.min(units,burst))*step)
 if allowed>now then return allowed-now end
 nexts[i]=math.max(now,next)+step*units
end
for i=1,#KEYS-1 do
 local key=KEYS[i]
 redis.call("HSET",key,"n",nexts[i])
 redis.call("PEXPIRE",key,nexts[i]-now+60000)
end
return 0
`)
var cooldownScript = redis.NewScript(`
if #KEYS>3 and redis.call("EXISTS",KEYS[4])==1 then return 0 end
local stamp=redis.call("TIME")
local now=tonumber(stamp[1])*1000+math.floor(tonumber(stamp[2])/1000)
local wanted=now+tonumber(ARGV[1])
local previous=redis.call("GET",KEYS[2])
if KEYS[1]~=KEYS[3] then
 if previous and previous~=KEYS[1] then
  local global=tonumber(redis.call("HGET",KEYS[3],"c")) or 0
  local next=tonumber(redis.call("HGET",KEYS[3],"n")) or 0
  redis.call("HSET",KEYS[3],"c",math.max(wanted,global))
  redis.call("PEXPIRE",KEYS[3],math.max(wanted,global,next)-now+60000)
 end
 redis.call("SET",KEYS[2],KEYS[1],"PX",5000)
end
local old=tonumber(redis.call("HGET",KEYS[1],"c")) or 0
if wanted>old then redis.call("HSET",KEYS[1],"c",wanted) end
local next=tonumber(redis.call("HGET",KEYS[1],"n")) or 0
redis.call("PEXPIRE",KEYS[1],math.max(wanted,old,next)-now+60000)
return 1
`)

func (r *Runtime) redisReserve(ctx context.Context, tenantID string, b []sendBucket, units int) (time.Duration, error) {
	keys := make([]string, 0, len(b)+1)
	args := []any{units}
	for _, v := range b {
		keys = append(keys, r.redisBucket(v.key))
		args = append(args, int64(math.Ceil(1000/v.rate)), int64(v.burst))
	}
	keys = append(keys, sharedcache.TelegramErasureFence(r.botID, tenantID))
	ms, err := reserveScript.Run(ctx, r.redisClient, keys, args...).Int64()
	if err == nil && ms < 0 {
		return 0, sharedcache.ErrTenantRoutingCleared
	}
	return time.Duration(ms) * time.Millisecond, err
}
func (r *Runtime) redisCooldown(ctx context.Context, key string, d time.Duration) error {
	keys := []string{r.redisBucket(key), r.redisBucket("flood-observation"), r.redisBucket("account")}
	if r.customOwner != "" {
		keys = append(keys, sharedcache.TelegramErasureFence(r.botID, r.customOwner))
	}
	return cooldownScript.Run(ctx, r.redisClient, keys, d.Milliseconds()).Err()
}
