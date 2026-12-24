// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package sessions 提供基于 MySQL interactive_sessions（与进程内内存回退）的多副本共享交互态存储，
// 替代 2.x 进程内内存 FSM（投稿状态、申诉输入、临时图片上下文及 Bot-First 一次性绑定 Challenge）。
package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	KindSubmissionFSM     = "submission_fsm"
	KindAppealInput       = "appeal_input"
	KindImageContext      = "image_context"
	KindMainBotMenu       = "main_bot_menu"
	KindChatBindChallenge = "chat_bind_challenge"
)

var (
	// ErrNotFound 表示会话不存在、已过期或不属于当前租户。
	ErrNotFound = errors.New("交互会话不存在或已过期")
)

// Record 表示一条持久化的租户隔离交互状态记录。
type Record struct {
	ID          string          `json:"id"`
	TenantID    string          `json:"tenant_id"`
	ActorID     int64           `json:"actor_id"`
	SessionKind string          `json:"session_kind"`
	StateKey    string          `json:"state_key"`
	Payload     json.RawMessage `json:"payload"`
	ExpiresAt   time.Time       `json:"expires_at"`
}

// Store 提供多副本共享的 interactive_sessions 读写与原子消费能力。
// 当 scoped 为 nil 时自动降级为进程内内存存储（All-in-One 无 DB 场景或单测友好）。
type Store struct {
	scoped  *database.ScopedDB
	dialect database.Dialect
	nowFn   func() time.Time

	memMu sync.Mutex
	mem   map[string]Record
}

// NewStore 构造共享交互会话存储。
func NewStore(scoped *database.ScopedDB, dialect database.Dialect) *Store {
	if dialect == "" {
		dialect = database.DialectMySQL
	}
	return &Store{
		scoped:  scoped,
		dialect: dialect,
		nowFn:   func() time.Time { return time.Now().UTC() },
		mem:     make(map[string]Record),
	}
}

func memKey(tenantID, kind string, actorID int64, stateKey string) string {
	return fmt.Sprintf("%s|%s|%d|%s", tenantID, kind, actorID, stateKey)
}

// Put 幂等写入或更新交互态记录（按 tenant_id + session_kind + actor_id + state_key 唯一）。
func (s *Store) Put(ctx context.Context, kind string, actorID int64, stateKey string, payload any, ttl time.Duration) (*Record, error) {
	tenantID, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	kind = strings.TrimSpace(kind)
	stateKey = strings.TrimSpace(stateKey)
	if kind == "" || stateKey == "" {
		return nil, errors.New("session_kind 与 state_key 不能为空")
	}
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("序列化交互会话载荷失败: %w", err)
	}
	now := s.nowFn()
	expiresAt := now.Add(ttl)
	rec := Record{
		ID:          database.NewUUIDv7Hex(),
		TenantID:    tenantID,
		ActorID:     actorID,
		SessionKind: kind,
		StateKey:    stateKey,
		Payload:     raw,
		ExpiresAt:   expiresAt,
	}

	if s.scoped == nil {
		s.memMu.Lock()
		s.mem[memKey(tenantID, kind, actorID, stateKey)] = rec
		s.memMu.Unlock()
		return &rec, nil
	}

	nowStr := now.Format("2006-01-02 15:04:05.000000")
	expStr := expiresAt.Format("2006-01-02 15:04:05.000000")
	if s.dialect == database.DialectSQLite {
		_, err = s.scoped.ExecContext(ctx, `
			INSERT INTO interactive_sessions
				(id, tenant_id, actor_id, session_kind, state_key, payload, expires_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(tenant_id, session_kind, actor_id, state_key) DO UPDATE SET
				payload = excluded.payload,
				expires_at = excluded.expires_at,
				updated_at = excluded.updated_at
		`, rec.ID, tenantID, actorID, kind, stateKey, string(raw), expStr, nowStr, nowStr)
	} else {
		_, err = s.scoped.ExecContext(ctx, `
			INSERT INTO interactive_sessions
				(id, tenant_id, actor_id, session_kind, state_key, payload, expires_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE
				payload = VALUES(payload),
				expires_at = VALUES(expires_at),
				updated_at = VALUES(updated_at)
		`, rec.ID, tenantID, actorID, kind, stateKey, string(raw), expStr, nowStr, nowStr)
	}
	if err != nil {
		return nil, fmt.Errorf("写入交互会话失败: %w", err)
	}
	return &rec, nil
}

// Get 读取当前租户作用域内尚未过期的交互会话。
func (s *Store) Get(ctx context.Context, kind string, actorID int64, stateKey string) (*Record, error) {
	tenantID, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	now := s.nowFn()
	if s.scoped == nil {
		s.memMu.Lock()
		defer s.memMu.Unlock()
		k := memKey(tenantID, kind, actorID, stateKey)
		rec, ok := s.mem[k]
		if !ok || now.After(rec.ExpiresAt) {
			delete(s.mem, k)
			return nil, ErrNotFound
		}
		return &rec, nil
	}

	row, err := s.scoped.QueryRowContext(ctx, `
		SELECT id, tenant_id, actor_id, session_kind, state_key, CAST(payload AS CHAR), CAST(expires_at AS CHAR)
		FROM interactive_sessions
		WHERE tenant_id = ? AND session_kind = ? AND actor_id = ? AND state_key = ?
	`, tenantID, strings.TrimSpace(kind), actorID, strings.TrimSpace(stateKey))
	if err != nil {
		return nil, err
	}
	var rec Record
	var payloadStr, expRaw string
	if err := row.Scan(&rec.ID, &rec.TenantID, &rec.ActorID, &rec.SessionKind, &rec.StateKey, &payloadStr, &expRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	exp, ok := parseTime(expRaw)
	if !ok || now.After(exp) {
		_ = s.Delete(ctx, kind, actorID, stateKey)
		return nil, ErrNotFound
	}
	rec.Payload = json.RawMessage(payloadStr)
	rec.ExpiresAt = exp
	return &rec, nil
}

// Consume 原子读取并删除一次性交互会话（防重放，适用于绑定 Challenge 等单次令牌）。
func (s *Store) Consume(ctx context.Context, kind string, actorID int64, stateKey string) (*Record, error) {
	tenantID, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	now := s.nowFn()
	if s.scoped == nil {
		s.memMu.Lock()
		defer s.memMu.Unlock()
		k := memKey(tenantID, kind, actorID, stateKey)
		rec, ok := s.mem[k]
		if !ok {
			return nil, ErrNotFound
		}
		delete(s.mem, k)
		if now.After(rec.ExpiresAt) {
			return nil, ErrNotFound
		}
		return &rec, nil
	}

	tx, err := s.scoped.BeginTenantTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	row, err := tx.QueryRowContext(ctx, `
		SELECT id, tenant_id, actor_id, session_kind, state_key, CAST(payload AS CHAR), CAST(expires_at AS CHAR)
		FROM interactive_sessions
		WHERE tenant_id = ? AND session_kind = ? AND actor_id = ? AND state_key = ?
	`, tenantID, strings.TrimSpace(kind), actorID, strings.TrimSpace(stateKey))
	if err != nil {
		return nil, err
	}
	var rec Record
	var payloadStr, expRaw string
	if err := row.Scan(&rec.ID, &rec.TenantID, &rec.ActorID, &rec.SessionKind, &rec.StateKey, &payloadStr, &expRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `
		DELETE FROM interactive_sessions
		WHERE tenant_id = ? AND session_kind = ? AND actor_id = ? AND state_key = ?
	`, tenantID, strings.TrimSpace(kind), actorID, strings.TrimSpace(stateKey))
	if err != nil {
		return nil, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return nil, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	exp, ok := parseTime(expRaw)
	if !ok || now.After(exp) {
		return nil, ErrNotFound
	}
	rec.Payload = json.RawMessage(payloadStr)
	rec.ExpiresAt = exp
	return &rec, nil
}

// Delete 删除指定交互会话。
func (s *Store) Delete(ctx context.Context, kind string, actorID int64, stateKey string) error {
	tenantID, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if s.scoped == nil {
		s.memMu.Lock()
		delete(s.mem, memKey(tenantID, kind, actorID, stateKey))
		s.memMu.Unlock()
		return nil
	}
	_, err = s.scoped.ExecContext(ctx, `
		DELETE FROM interactive_sessions
		WHERE tenant_id = ? AND session_kind = ? AND actor_id = ? AND state_key = ?
	`, tenantID, strings.TrimSpace(kind), actorID, strings.TrimSpace(stateKey))
	return err
}

// DeleteActorSessions removes one actor's sessions with keys in the given prefix.
func (s *Store) DeleteActorSessions(ctx context.Context, kind string, actorID int64, prefix string) error {
	tenantID, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if s.scoped == nil {
		s.memMu.Lock()
		defer s.memMu.Unlock()
		for key, record := range s.mem {
			if record.TenantID == tenantID && record.SessionKind == kind && record.ActorID == actorID && strings.HasPrefix(record.StateKey, prefix) {
				delete(s.mem, key)
			}
		}
		return nil
	}
	pattern := strings.NewReplacer("=", "==", "%", "=%", "_", "=_").Replace(prefix) + "%"
	_, err = s.scoped.ExecContext(ctx, `DELETE FROM interactive_sessions
		WHERE tenant_id=? AND session_kind=? AND actor_id=? AND state_key LIKE ? ESCAPE '='`, tenantID, kind, actorID, pattern)
	return err
}

// CleanupExpired 清理当前租户下已过期的交互态记录。
func (s *Store) CleanupExpired(ctx context.Context) (int64, error) {
	tenantID, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return 0, err
	}
	now := s.nowFn()
	if s.scoped == nil {
		s.memMu.Lock()
		defer s.memMu.Unlock()
		var removed int64
		for k, v := range s.mem {
			if v.TenantID == tenantID && now.After(v.ExpiresAt) {
				delete(s.mem, k)
				removed++
			}
		}
		return removed, nil
	}
	res, err := s.scoped.ExecContext(ctx, `
		DELETE FROM interactive_sessions
		WHERE tenant_id = ? AND expires_at < ?
	`, tenantID, now.Format("2006-01-02 15:04:05.000000"))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RunExpiry reclaims expired sessions in the caller's tenant.
func (s *Store) RunExpiry(ctx context.Context, log *slog.Logger) {
	timer := time.NewTicker(10 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			call, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := s.CleanupExpired(call)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Warn("已到期交互会话稍后清理")
			}
		}
	}
}

func parseTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
