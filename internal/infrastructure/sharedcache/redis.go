// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package sharedcache

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/redis/go-redis/v9"
)

const configChannel = ":tenant-config:invalidations:v1"

type Store struct {
	client *redis.Client
	prefix string
}

func Open(cfg *config.Config) (*Store, error) {
	if cfg == nil || cfg.Env == nil {
		return nil, nil
	}
	uri := strings.TrimSpace(cfg.Env.Get("REDIS_URL"))
	if uri == "" {
		return nil, nil
	}
	opts, err := redis.ParseURL(uri)
	if err != nil {
		return nil, errors.New("invalid REDIS_URL")
	}
	opts.MaxRetries = -1
	opts.PoolSize = 6
	opts.DialTimeout = 2 * time.Second
	opts.ReadTimeout = 2 * time.Second
	opts.WriteTimeout = 2 * time.Second
	name := cfg.Env.GetDefault("REDIS_NAMESPACE", cfg.Env.GetDefault(config.KeyMySQLDatabase, "sakura_bot_db"))
	namespace := sha256.Sum256([]byte(name))
	return &Store{client: redis.NewClient(opts), prefix: "sakura:" + hex.EncodeToString(namespace[:12])}, nil
}
func (s *Store) Client() *redis.Client {
	if s == nil {
		return nil
	}
	return s.client
}
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	return s.client.Close()
}
func (s *Store) Ping(ctx context.Context) error { return s.client.Ping(ctx).Err() }

var slidingWindow = redis.NewScript(`
local t=redis.call('TIME')
local now=t[1]*1000+math.floor(t[2]/1000)
redis.call('ZREMRANGEBYSCORE',KEYS[1],'-inf',now-ARGV[1])
if redis.call('ZCARD',KEYS[1])>=tonumber(ARGV[2]) then return 0 end
redis.call('ZADD',KEYS[1],now,ARGV[3])
redis.call('PEXPIRE',KEYS[1],ARGV[1])
return 1`)

func (s *Store) Allow(ctx context.Context, group, subject string, limit int, window time.Duration) (bool, error) {
	digest := sha256.Sum256([]byte(subject))
	key := s.prefix + ":rl:" + group + ":" + hex.EncodeToString(digest[:16])
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return false, err
	}
	n, err := slidingWindow.Run(ctx, s.client, []string{key}, window.Milliseconds(), limit, hex.EncodeToString(nonce[:])).Int()
	return n == 1, err
}

// Only a namespace is broadcast. Every subscriber reloads from its own scoped database.
func (s *Store) Notify(ctx context.Context, namespace string) error {
	if s == nil {
		return nil
	}
	return s.client.Publish(ctx, s.prefix+configChannel, namespace).Err()
}
func (s *Store) Watch(ctx context.Context, namespace string, wake func()) {
	if s == nil {
		return
	}
	sub := s.client.Subscribe(ctx, s.prefix+configChannel)
	defer sub.Close()
	ch := sub.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			if msg.Payload == namespace {
				wake()
			}
		}
	}
}
