// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package billing 实现 Sakura-Bot 3.0 P2 商业化 MVP 闭环（RFC §8.1 ~ §8.5）：
//   - AI 默认关闭（显式启用）、无单次推理 max_tokens 硬截断；
//   - 信用分层 + 在途软预占敞口保护（彻底阻断低余额并发刷穿）+ 真实用量/断流估算精确后结幂等账本；
//   - Plans & Entitlements 套餐权益与 7 天宽限期只读降级；
//   - 统一 PaymentProvider 抽象与幂等回调入账；
//   - 分模式 SSRF 防护的信封加密 BYOK 凭据管理。
package billing

import (
	"errors"
	"math/big"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
)

const (
	// MicrosPerUSD 表示货币最小计量精度（$1.00 = 1,000,000 micros，整型防浮点精度误差）。
	MicrosPerUSD int64 = 1_000_000

	BillingModePlatform = "platform"
	BillingModeUnpriced = "unpriced"
	BillingModeBYOK     = "byok"

	CreditTierPrepaid    = "prepaid"
	CreditTierTrusted    = "trusted"
	CreditTierEnterprise = "enterprise"

	ExposureStatusOpen     = "open"
	ExposureStatusSettled  = "settled"
	ExposureStatusReleased = "released"

	LedgerTypeCreditGrant = "credit_grant"
	LedgerTypeTopUp       = "topup"
	LedgerTypeAIUsage     = "ai_usage"
	LedgerTypeRefund      = "refund"
	LedgerTypeAdjustment  = "adjustment"

	SubStatusActive             = "active"
	SubStatusGracePeriod        = "grace_period"
	SubStatusDowngradedReadOnly = "downgraded_readonly"

	DefaultMinReserveMicros int64 = 5_000 // 默认单次在途软预占 $0.005（仅用于防并发刷穿，绝不截断单次长输出）
	DefaultExposureTTL            = 10 * time.Minute
)

var (
	// ErrAIDisabled 表示租户尚未显式开启 AI 功能（RFC §8.1 默认关闭）。
	ErrAIDisabled = errors.New("当前租户尚未启用 AI 功能")
	// ErrInsufficientBalance 表示账户可用余额加授信额度不足以承接新的 Platform API 请求。
	ErrInsufficientBalance = errors.New("账户可用 Credits 余额不足，请充值或切换至 BYOK 模式")
	// ErrInflightLimitExceeded 表示低余额预付账户当前并发在途槽位已满（防并发刷穿）。
	ErrInflightLimitExceeded = errors.New("当前账户在途并发 AI 请求已达风险敞口上限，请等待当前请求完成或充值")
	// ErrEntitlementExceeded 表示超出当前套餐的资源/功能配额上限。
	ErrEntitlementExceeded = errors.New("已达到当前套餐配额上限，请升级套餐")
	// ErrSubscriptionReadOnly 表示套餐超宽限期已降级为只读保护模式。
	ErrSubscriptionReadOnly = errors.New("订阅已过宽限期，当前资源处于只读保护状态，历史数据已保留，请续费后恢复写入")
)

// Account 表示租户级账务账户（行级锁主体，彻底淘汰 qa_billing_lock）。
type Account struct {
	TenantID                 string `json:"tenant_id"`
	AvailableBalanceMicros   int64  `json:"available_balance_micros"`
	ReservedExposureMicros   int64  `json:"reserved_exposure_micros"`
	CreditLimitMicros        int64  `json:"credit_limit_micros"`
	CreditTier               string `json:"credit_tier"`
	MaxInflightPlatform      int    `json:"max_inflight_platform"`
	AIEnabled                bool   `json:"ai_enabled"`
	AutoTopUpEnabled         bool   `json:"auto_topup_enabled"`
	AutoTopUpThresholdMicros int64  `json:"auto_topup_threshold_micros"`
	AutoTopUpAmountMicros    int64  `json:"auto_topup_amount_micros"`
	LowBalanceAlertMicros    int64  `json:"low_balance_alert_micros"`
}

// SpendableMicros 返回当前可承接新请求的有效可用额度（余额 + 授信 - 在途预占）。
func (a Account) SpendableMicros() int64 {
	return a.AvailableBalanceMicros + a.CreditLimitMicros - a.ReservedExposureMicros
}

// ModelPrice 表示模型版本化单价（单位：micros / 1,000,000 tokens）。
type ModelPrice struct {
	Provider              string `json:"provider"`
	Model                 string `json:"model"`
	PriceVersion          string `json:"price_version"`
	InputMicrosPer1M      int64  `json:"input_micros_per_1m"`
	OutputMicrosPer1M     int64  `json:"output_micros_per_1m"`
	CacheReadMicrosPer1M  int64  `json:"cache_read_micros_per_1m"`
	CacheWriteMicrosPer1M int64  `json:"cache_write_micros_per_1m"`
	ReasoningMicrosPer1M  int64  `json:"reasoning_micros_per_1m"`
	MinReserveMicros      int64  `json:"min_reserve_micros"`
	ContextWindow         int    `json:"context_window"`
}

// CalculateCostMicros 按真实或兜底估算 Token 明细计算应付费用（单位：micros，向上取整防止零成本刷量）。
//   - PromptTokens 若包含 CacheReadTokens，按非缓存输入 + 缓存命中折扣价分别计费；
//   - CompletionTokens 若包含 ReasoningTokens 且配置了独立推理单价，则按推理单价计费，否则按输出单价计费；
//   - ImageTokens / AudioTokens 是 PromptTokens 的组成部分（供应商在 prompt_tokens_details 等细分字段中给出），
//     已计入输入费用，避免带图片或音频的请求重复计费。
//
// 正费用超过 int64 能表示的范围时，返回负值交由结算流程处理。
func CalculateCostMicros(u llm.Usage, p ModelPrice) int64 {
	reasoningPrice := p.ReasoningMicrosPer1M
	if reasoningPrice <= 0 {
		reasoningPrice = p.OutputMicrosPer1M
	}
	cacheReadPrice := p.CacheReadMicrosPer1M
	if cacheReadPrice <= 0 {
		cacheReadPrice = p.InputMicrosPer1M / 4
	}
	cacheWritePrice := p.CacheWriteMicrosPer1M
	if cacheWritePrice <= 0 {
		cacheWritePrice = p.InputMicrosPer1M
	}

	// All price terms have the same denominator. Sum the exact numerator
	// before dividing and rounding once.
	var numerator, term, operand big.Int
	addCost := func(tokens, deductedTokens int, price int64) {
		term.SetInt64(int64(tokens))
		operand.SetInt64(int64(deductedTokens))
		term.Sub(&term, &operand)
		operand.SetInt64(price)
		term.Mul(&term, &operand)
		numerator.Add(&numerator, &term)
	}
	if u.PromptTokens > u.CacheReadTokens {
		addCost(u.PromptTokens, u.CacheReadTokens, p.InputMicrosPer1M)
	}
	addCost(u.CacheReadTokens, 0, cacheReadPrice)
	addCost(u.CacheWriteTokens, 0, cacheWritePrice)
	if u.CompletionTokens > u.ReasoningTokens {
		addCost(u.CompletionTokens, u.ReasoningTokens, p.OutputMicrosPer1M)
	}
	addCost(u.ReasoningTokens, 0, reasoningPrice)

	if numerator.Sign() <= 0 {
		return 0
	}
	const tokensPerPriceUnit = 1_000_000
	operand.SetInt64(tokensPerPriceUnit - 1)
	numerator.Add(&numerator, &operand)
	operand.SetInt64(tokensPerPriceUnit)
	numerator.Quo(&numerator, &operand)
	if !numerator.IsInt64() {
		return -1
	}
	return numerator.Int64()
}

// UsageRecord 表示对外暴露的 AI 用量明细（仅暴露 UUIDv7 public_id，绝不暴露自增整型 ID）。
type UsageRecord struct {
	DistributionRuleID string          `json:"distribution_rule_id,omitempty"`
	ManagedChatID      string          `json:"managed_chat_id,omitempty"`
	PublicID           string          `json:"id"`
	TenantID           string          `json:"tenant_id"`
	CommunityID        string          `json:"community_id,omitempty"`
	ActorUserID        string          `json:"actor_user_id,omitempty"`
	FeatureCode        string          `json:"feature_code"`
	IdempotencyKey     string          `json:"idempotency_key"`
	BillingMode        string          `json:"billing_mode"`
	Provider           string          `json:"provider"`
	Model              string          `json:"model"`
	UsageSource        llm.UsageSource `json:"usage_source"`
	InputTokens        int             `json:"input_tokens"`
	OutputTokens       int             `json:"output_tokens"`
	CacheReadTokens    int             `json:"cache_read_tokens"`
	CacheWriteTokens   int             `json:"cache_write_tokens"`
	ReasoningTokens    int             `json:"reasoning_tokens"`
	ImageTokens        int             `json:"image_tokens"`
	AudioTokens        int             `json:"audio_tokens"`
	PriceVersion       string          `json:"price_version"`
	TotalCostMicros    int64           `json:"total_cost_micros"`
	SettlementStatus   string          `json:"settlement_status"`
	CreatedAt          time.Time       `json:"created_at"`
}

// LedgerEntry 表示追加式不可篡改账本流水（仅暴露 UUIDv7 public_id）。
type LedgerEntry struct {
	PublicID           string    `json:"id"`
	TenantID           string    `json:"tenant_id"`
	EntryType          string    `json:"entry_type"`
	AmountMicros       int64     `json:"amount_micros"`
	BalanceAfterMicros int64     `json:"balance_after_micros"`
	IdempotencyKey     string    `json:"idempotency_key"`
	ReferenceID        string    `json:"reference_id,omitempty"`
	Note               string    `json:"note,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}
