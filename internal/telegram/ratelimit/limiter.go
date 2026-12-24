// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package ratelimit 实现共享平台 Bot 的四级优先级与多租户防噪声邻居双层令牌桶限流（RFC §5.4）：
//   - P0 (Safety): Guard 反垃圾删帖/封禁、入群验证、紧急中断（受全局安全保留槽保护）；
//   - P1 (Interactive): 命令回复、审核按钮回调、绑定校验；
//   - P2 (AI): 助手问答流式编辑（节流）；
//   - P3 (Background): 自动转发、定时摘要、批量清理、通知。
package ratelimit

import (
	"fmt"
	"sync"
	"time"
)

// Priority 定义四级业务发送优先级（数值越小优先级越高）。
type Priority int

const (
	PrioritySafety      Priority = 0 // P0: Guard 反垃圾与安全防护
	PriorityInteractive Priority = 1 // P1: 实时命令与审核回调
	PriorityAI          Priority = 2 // P2: 交互式 AI 流式输出
	PriorityBackground  Priority = 3 // P3: 自动转发与后台批处理
)

// Config 控制共享 Bot 双层令牌桶参数。
type Config struct {
	// GlobalRatePerSec 平台单 Bot 全局每秒发送上限（Telegram 约 30/s，保守默认 28/s）。
	GlobalRatePerSec float64
	// GlobalBurst 全局突发容量。
	GlobalBurst float64
	// SafetyReserveRatio 为 P0/P1 保留的全局桶最低余量比例（例如 0.30 表示 P2/P3 不可耗尽最后 30% 全局令牌）。
	SafetyReserveRatio float64
	// TenantFairShareRatio 单租户最大公平占比（默认 0.15，防单个被 Raid 租户打爆共享 Bot）。
	TenantFairShareRatio float64
	// TenantBurst 单租户突发容量。
	TenantBurst float64
	// ChatRatePerMin 单 Chat 每分钟上限（Telegram 群组约 20/min）。
	ChatRatePerMin float64
	// ChatBurst 单 Chat 突发容量。
	ChatBurst float64
}

// DefaultConfig 返回面向共享主 Bot 的保守防噪声邻居默认配置。
func DefaultConfig() Config {
	return Config{
		GlobalRatePerSec:     28,
		GlobalBurst:          28,
		SafetyReserveRatio:   0.30,
		TenantFairShareRatio: 0.15,
		TenantBurst:          6,
		ChatRatePerMin:       20,
		ChatBurst:            5,
	}
}

// Decision 表示一次限流准入判定。
type Decision struct {
	Allowed    bool
	RetryAfter time.Duration
	Reason     string
}

type tokenBucket struct {
	tokens     float64
	capacity   float64
	ratePerSec float64
	lastRefill time.Time
}

func newBucket(ratePerSec, capacity float64, now time.Time) *tokenBucket {
	return &tokenBucket{
		tokens:     capacity,
		capacity:   capacity,
		ratePerSec: ratePerSec,
		lastRefill: now,
	}
}

func (b *tokenBucket) refill(now time.Time) {
	if now.After(b.lastRefill) {
		elapsed := now.Sub(b.lastRefill).Seconds()
		b.tokens += elapsed * b.ratePerSec
		if b.tokens > b.capacity {
			b.tokens = b.capacity
		}
		b.lastRefill = now
	}
}

func (b *tokenBucket) waitFor(minRemaining float64) time.Duration {
	need := (minRemaining + 1) - b.tokens
	if need <= 0 || b.ratePerSec <= 0 {
		return 0
	}
	sec := need / b.ratePerSec
	if sec < 0.05 {
		sec = 0.05
	}
	return time.Duration(sec * float64(time.Second))
}

// SharedBotLimiter 是进程内双层公平限流器（自部署默认驱动；SaaS 多副本可扩展相同语义至 Redis Lua）。
type SharedBotLimiter struct {
	mu             sync.Mutex
	cfg            Config
	global         *tokenBucket
	tenantBuckets  map[string]*tokenBucket
	chatBuckets    map[string]*tokenBucket
	floodWaitUntil map[string]time.Time
}

// NewSharedBotLimiter 创建共享 Bot 防噪声邻居限流器。
func NewSharedBotLimiter(cfg Config) *SharedBotLimiter {
	if cfg.GlobalRatePerSec <= 0 {
		cfg = DefaultConfig()
	}
	now := time.Now().UTC()
	return &SharedBotLimiter{
		cfg:            cfg,
		global:         newBucket(cfg.GlobalRatePerSec, cfg.GlobalBurst, now),
		tenantBuckets:  make(map[string]*tokenBucket),
		chatBuckets:    make(map[string]*tokenBucket),
		floodWaitUntil: make(map[string]time.Time),
	}
}

// RecordFloodWait 登记 Telegram 429 RETRY_AFTER 冷却窗口（chatID == 0 表示全局冷却）。
func (l *SharedBotLimiter) RecordFloodWait(accountID string, chatID int64, retryAfter time.Duration, now time.Time) {
	if retryAfter <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := floodKey(accountID, chatID)
	until := now.Add(retryAfter)
	if prev, ok := l.floodWaitUntil[key]; !ok || until.After(prev) {
		l.floodWaitUntil[key] = until
	}
}

// AllowAt 判断指定租户在目标 Chat 发起某优先级请求是否放行。
// 关键保障：
//  1. 命中 FloodWait 冷却期时精准拒绝并返回剩余冷却时间；
//  2. P2/P3 不可消耗为 P0/P1 保留的全局安全余量（SafetyReserveRatio）；
//  3. 单个租户受 TenantFairShareRatio 约束，超限时仅延迟自身，绝不拖垮其他租户；
//  4. 单 Chat 受 20 msg/min 约束，防单群刷屏触发 Telegram 群级限流。
func (l *SharedBotLimiter) AllowAt(accountID, tenantID string, chatID int64, prio Priority, now time.Time) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()

	// 1. 检查全局或单 Chat FloodWait 冷却期。
	for _, key := range []string{floodKey(accountID, 0), floodKey(accountID, chatID)} {
		if until, ok := l.floodWaitUntil[key]; ok {
			if now.Before(until) {
				return Decision{Allowed: false, RetryAfter: until.Sub(now), Reason: "telegram_flood_wait"}
			}
			delete(l.floodWaitUntil, key)
		}
	}

	// 2. 检查平台总桶（为 P0/P1 保留安全余量）。
	l.global.refill(now)
	globalFloor := 0.0
	if prio >= PriorityAI {
		globalFloor = l.cfg.GlobalBurst * l.cfg.SafetyReserveRatio
	}
	if l.global.tokens-1 < globalFloor {
		return Decision{
			Allowed:    false,
			RetryAfter: l.global.waitFor(globalFloor),
			Reason:     "global_safety_reserve",
		}
	}

	// 3. 检查租户公平桶（防止单个噪声租户独占平台共享 Bot）。
	tb := l.tenantBuckets[tenantID]
	if tb == nil {
		rate := l.cfg.GlobalRatePerSec * l.cfg.TenantFairShareRatio
		if rate < 1 {
			rate = 1
		}
		tb = newBucket(rate, l.cfg.TenantBurst, now)
		l.tenantBuckets[tenantID] = tb
	}
	tb.refill(now)
	// P0 安全操作允许适度突破 P2/P3 的租户余量下限，仍受绝对零值约束。
	tenantFloor := 0.0
	if prio >= PriorityAI {
		tenantFloor = l.cfg.TenantBurst * 0.25
	}
	if tb.tokens-1 < tenantFloor {
		return Decision{
			Allowed:    false,
			RetryAfter: tb.waitFor(tenantFloor),
			Reason:     "tenant_fair_share",
		}
	}

	// 4. 检查单 Chat 桶。
	ck := fmt.Sprintf("%s:%d", accountID, chatID)
	cb := l.chatBuckets[ck]
	if cb == nil {
		cb = newBucket(l.cfg.ChatRatePerMin/60.0, l.cfg.ChatBurst, now)
		l.chatBuckets[ck] = cb
	}
	cb.refill(now)
	if cb.tokens < 1 {
		return Decision{
			Allowed:    false,
			RetryAfter: cb.waitFor(0),
			Reason:     "chat_rate_limit",
		}
	}

	// 全部通过后再原子扣减三层令牌，避免拒绝时错误扣费。
	l.global.tokens -= 1
	tb.tokens -= 1
	cb.tokens -= 1
	return Decision{Allowed: true}
}

func floodKey(accountID string, chatID int64) string {
	return fmt.Sprintf("%s:%d", accountID, chatID)
}
