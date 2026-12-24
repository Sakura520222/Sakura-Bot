// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package configstore 实现 Sakura-Bot 3.0 基于 MySQL 的租户配置存储平面、
// 版本号热同步缓存（支持内存与未来 Redis Pub/Sub 失效广播）以及 2.6.x 本地配置文件自动幂等导入器。
package configstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

// 预定义配置命名空间常量（替代原单一大 JSON 耦合）。
const (
	NamespaceLegacyConfig = "legacy_config"
	NamespaceChannels     = "channels"
	NamespaceGuard        = "guard"
	NamespaceAI           = "ai"
	NamespaceForwarding   = "forwarding"
	NamespaceInteraction  = "interaction"
	NamespaceSchedules    = "schedules"
	NamespacePollState    = "poll_regenerations"
)

var (
	// ErrConfigNotFound 目标租户的指定配置命名空间尚不存在。
	ErrConfigNotFound = errors.New("租户配置命名空间不存在")
	// ErrVersionConflict 写入配置时发生乐观锁版本号冲突。
	ErrVersionConflict = errors.New("配置版本冲突，请刷新后重试")
)

// ConfigEntry 表示一条版本化的租户命名空间配置。
type ConfigEntry struct {
	TenantID  string          `json:"tenant_id"`
	Namespace string          `json:"namespace"`
	Version   int64           `json:"version"`
	Payload   json.RawMessage `json:"payload"`
	UpdatedBy string          `json:"updated_by"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// InvalidationEvent 表示配置变更失效通知（内存或 Redis Pub/Sub 跨进程广播）。
type InvalidationEvent struct {
	TenantID  string
	Namespace string
	Version   int64
}

// InvalidationBus 抽象配置失效广播总线（自部署用内存实现，SaaS 接入 Redis Pub/Sub）。
type InvalidationBus interface {
	Publish(ctx context.Context, evt InvalidationEvent) error
	Subscribe(handler func(InvalidationEvent)) (unsubscribe func())
}

// MemoryInvalidationBus 是零外部依赖的进程内配置失效广播实现（All-in-One 默认驱动）。
type MemoryInvalidationBus struct {
	mu     sync.RWMutex
	nextID int
	subs   map[int]func(InvalidationEvent)
}

// NewMemoryInvalidationBus 创建进程内失效广播总线。
func NewMemoryInvalidationBus() *MemoryInvalidationBus {
	return &MemoryInvalidationBus{subs: make(map[int]func(InvalidationEvent))}
}

// Publish 同步通知本进程全部订阅者。
func (b *MemoryInvalidationBus) Publish(_ context.Context, evt InvalidationEvent) error {
	b.mu.RLock()
	handlers := make([]func(InvalidationEvent), 0, len(b.subs))
	for _, fn := range b.subs {
		handlers = append(handlers, fn)
	}
	b.mu.RUnlock()
	for _, fn := range handlers {
		fn(evt)
	}
	return nil
}

// Subscribe 注册失效监听函数，返回取消订阅回调。
func (b *MemoryInvalidationBus) Subscribe(handler func(InvalidationEvent)) func() {
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	b.subs[id] = handler
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		delete(b.subs, id)
		b.mu.Unlock()
	}
}

type cacheKey struct {
	tenantID  string
	namespace string
}

type cachedItem struct {
	entry     ConfigEntry
	expiresAt time.Time
}

// Store 封装基于 ScopedDB 的租户配置存储、L1 版本缓存与失效同步。
type Store struct {
	db       *database.ScopedDB
	bus      InvalidationBus
	cacheTTL time.Duration
	dialect  database.Dialect

	mu    sync.RWMutex
	cache map[cacheKey]cachedItem
	unsub func()
}

// Options 配置 Store 行为。
type Options struct {
	Bus      InvalidationBus
	CacheTTL time.Duration
	Dialect  database.Dialect
}

// NewStore 构造租户配置存储。
func NewStore(scopedDB *database.ScopedDB, opts Options) *Store {
	if opts.CacheTTL <= 0 {
		opts.CacheTTL = 30 * time.Second
	}
	if opts.Bus == nil {
		opts.Bus = NewMemoryInvalidationBus()
	}
	if opts.Dialect == "" {
		opts.Dialect = database.DialectMySQL
	}
	s := &Store{
		db:       scopedDB,
		bus:      opts.Bus,
		cacheTTL: opts.CacheTTL,
		dialect:  opts.Dialect,
		cache:    make(map[cacheKey]cachedItem),
	}
	s.unsub = s.bus.Subscribe(func(evt InvalidationEvent) {
		s.invalidateLocal(evt.TenantID, evt.Namespace)
	})
	return s
}

// Close 释放广播订阅。
func (s *Store) Close() {
	if s.unsub != nil {
		s.unsub()
		s.unsub = nil
	}
}

// Get 读取当前租户的指定命名空间配置（优先命中有效 L1 缓存）。
func (s *Store) Get(ctx context.Context, namespace string) (*ConfigEntry, error) {
	tenantID, err := s.db.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return nil, errors.New("配置命名空间不能为空")
	}

	key := cacheKey{tenantID: tenantID, namespace: namespace}
	now := time.Now().UTC()
	s.mu.RLock()
	if item, ok := s.cache[key]; ok && now.Before(item.expiresAt) {
		entry := cloneEntry(item.entry)
		s.mu.RUnlock()
		return &entry, nil
	}
	s.mu.RUnlock()

	row, err := s.db.QueryRowContext(ctx,
		`SELECT tenant_id, namespace, version, payload, updated_by FROM tenant_configs WHERE tenant_id = ? AND namespace = ?`,
		tenantID, namespace,
	)
	if err != nil {
		return nil, err
	}
	var entry ConfigEntry
	var rawPayload []byte
	if err := row.Scan(&entry.TenantID, &entry.Namespace, &entry.Version, &rawPayload, &entry.UpdatedBy); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrConfigNotFound
		}
		return nil, err
	}
	entry.Payload = append(json.RawMessage(nil), rawPayload...)
	entry.UpdatedAt = now

	s.mu.Lock()
	s.cache[key] = cachedItem{entry: cloneEntry(entry), expiresAt: now.Add(s.cacheTTL)}
	s.mu.Unlock()
	return &entry, nil
}

// Put 写入或更新当前租户的指定命名空间配置。
// expectedVersion == 0 表示首次创建或无条件覆盖；expectedVersion > 0 启用乐观锁 CAS 校验。
func (s *Store) Put(ctx context.Context, namespace string, payload any, updatedBy string, expectedVersion int64) (*ConfigEntry, error) {
	tenantID, err := s.db.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return nil, errors.New("配置命名空间不能为空")
	}
	if strings.TrimSpace(updatedBy) == "" {
		updatedBy = "system"
	}

	var encoded []byte
	switch v := payload.(type) {
	case json.RawMessage:
		if !json.Valid(v) {
			return nil, errors.New("无效 JSON 载荷")
		}
		encoded = append([]byte(nil), v...)
	case []byte:
		if !json.Valid(v) {
			return nil, errors.New("无效 JSON 载荷")
		}
		encoded = append([]byte(nil), v...)
	default:
		encoded, err = json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("序列化配置载荷失败: %w", err)
		}
	}

	now := time.Now().UTC()
	nowStr := now.Format("2006-01-02 15:04:05.000000")
	var nextVersion int64

	err = s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		row, err := tx.QueryRowContext(ctx,
			`SELECT version FROM tenant_configs WHERE tenant_id = ? AND namespace = ?`,
			tenantID, namespace,
		)
		if err != nil {
			return err
		}
		var currentVer int64
		scanErr := row.Scan(&currentVer)
		if errors.Is(scanErr, sql.ErrNoRows) {
			if expectedVersion > 0 {
				return ErrVersionConflict
			}
			nextVersion = 1
			_, err = tx.ExecContext(ctx,
				`INSERT INTO tenant_configs (tenant_id, namespace, version, payload, updated_by, created_at, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				tenantID, namespace, nextVersion, string(encoded), updatedBy, nowStr, nowStr,
			)
			return err
		}
		if scanErr != nil {
			return scanErr
		}
		if expectedVersion > 0 && currentVer != expectedVersion {
			return fmt.Errorf("%w: 期望 v%d，实际 v%d", ErrVersionConflict, expectedVersion, currentVer)
		}
		nextVersion = currentVer + 1
		res, err := tx.ExecContext(ctx,
			`UPDATE tenant_configs SET version = ?, payload = ?, updated_by = ?, updated_at = ?
			 WHERE tenant_id = ? AND namespace = ? AND version = ?`,
			nextVersion, string(encoded), updatedBy, nowStr, tenantID, namespace, currentVer,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err == nil && affected == 0 {
			return ErrVersionConflict
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	_ = s.bus.Publish(ctx, InvalidationEvent{
		TenantID:  tenantID,
		Namespace: namespace,
		Version:   nextVersion,
	})
	return &ConfigEntry{
		TenantID:  tenantID,
		Namespace: namespace,
		Version:   nextVersion,
		Payload:   encoded,
		UpdatedBy: updatedBy,
		UpdatedAt: now,
	}, nil
}

// PutIfAbsent 仅在命名空间尚不存在时写入初始配置（用于启动期幂等导入），返回是否实际写入。
func (s *Store) PutIfAbsent(ctx context.Context, namespace string, payload any, updatedBy string) (bool, error) {
	if _, err := s.Get(ctx, namespace); err == nil {
		return false, nil
	} else if !errors.Is(err, ErrConfigNotFound) {
		return false, err
	}
	if _, err := s.Put(ctx, namespace, payload, updatedBy, 0); err != nil {
		return false, err
	}
	return true, nil
}

// UpsertSummaryWatermark 幂等写入某频道的总结水位线（替代 data/.last_summary_time.json）。
func (s *Store) UpsertSummaryWatermark(ctx context.Context, channelKey string, telegramChatID *int64, lastSummaryAt time.Time) error {
	tenantID, err := s.db.TenantID(ctx)
	if err != nil {
		return err
	}
	channelKey = strings.TrimSpace(channelKey)
	if channelKey == "" {
		return errors.New("channelKey 不能为空")
	}
	ts := lastSummaryAt.UTC().Format("2006-01-02 15:04:05.000000")
	nowStr := time.Now().UTC().Format("2006-01-02 15:04:05.000000")

	if s.dialect == database.DialectSQLite {
		_, err = s.db.ExecContext(ctx,
			`INSERT INTO summary_watermarks (tenant_id, channel_key, telegram_chat_id, last_summary_at, updated_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(tenant_id, channel_key) DO UPDATE SET
			   telegram_chat_id = COALESCE(excluded.telegram_chat_id, summary_watermarks.telegram_chat_id),
			   last_summary_at = excluded.last_summary_at,
			   updated_at = excluded.updated_at`,
			tenantID, channelKey, telegramChatID, ts, nowStr,
		)
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO summary_watermarks (tenant_id, channel_key, telegram_chat_id, last_summary_at, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON DUPLICATE KEY UPDATE
		   telegram_chat_id = COALESCE(VALUES(telegram_chat_id), telegram_chat_id),
		   last_summary_at = VALUES(last_summary_at),
		   updated_at = VALUES(updated_at)`,
		tenantID, channelKey, telegramChatID, ts, nowStr,
	)
	return err
}

// GetSummaryWatermark 读取当前租户下指定频道的总结水位线。
func (s *Store) GetSummaryWatermark(ctx context.Context, channelKey string) (time.Time, bool, error) {
	tenantID, err := s.db.TenantID(ctx)
	if err != nil {
		return time.Time{}, false, err
	}
	row, err := s.db.QueryRowContext(ctx,
		`SELECT CAST(last_summary_at AS CHAR) FROM summary_watermarks WHERE tenant_id = ? AND channel_key = ?`,
		tenantID, strings.TrimSpace(channelKey),
	)
	if err != nil {
		return time.Time{}, false, err
	}
	var raw string
	if err := row.Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, strings.TrimSpace(raw)); err == nil {
			return t.UTC(), true, nil
		}
	}
	return time.Time{}, false, fmt.Errorf("无法解析水位线时间 %q", raw)
}

func (s *Store) invalidateLocal(tenantID, namespace string) {
	s.mu.Lock()
	delete(s.cache, cacheKey{tenantID: tenantID, namespace: namespace})
	s.mu.Unlock()
}

func cloneEntry(in ConfigEntry) ConfigEntry {
	out := in
	if in.Payload != nil {
		out.Payload = append(json.RawMessage(nil), in.Payload...)
	}
	return out
}
