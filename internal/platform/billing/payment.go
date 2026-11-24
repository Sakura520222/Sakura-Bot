// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/Sakura520222/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	PaymentProviderStripe        = "stripe"
	PaymentProviderPaddle        = "paddle"
	PaymentProviderTelegramStars = "telegram_stars"
	PaymentProviderRedeemCode    = "redeem_code"
)

var (
	// ErrInvalidPaymentSignature 表示支付网关回调签名验证未通过。
	ErrInvalidPaymentSignature = errors.New("支付回调签名校验失败")
	// ErrUnknownPaymentProvider 表示未注册的支付渠道。
	ErrUnknownPaymentProvider = errors.New("未启用的支付渠道")
)

// PaymentWebhookEvent 表示经签名验证后归一化生成的支付入账事件。
type PaymentWebhookEvent struct {
	Provider        string `json:"provider"`
	ExternalOrderID string `json:"external_order_id"`
	ExternalEventID string `json:"external_event_id"`
	TenantID        string `json:"tenant_id"`
	AmountMicros    int64  `json:"amount_micros"`
	Currency        string `json:"currency"`
	CreditsMicros   int64  `json:"credits_micros"`
	PlanCode        string `json:"plan_code,omitempty"`
	Note            string `json:"note,omitempty"`
}

// PaymentProvider 抽象统一支付网关（可插拔对接 Stripe / Paddle / Telegram Stars / 兑换码，RFC §8.5）。
type PaymentProvider interface {
	Name() string
	VerifyWebhook(payload []byte, signature string) (*PaymentWebhookEvent, error)
}

// HMACPaymentProvider 提供通用 HMAC-SHA256 签名的支付回调适配器（适用于 Stripe / Paddle / Stars Webhook 网关校验）。
type HMACPaymentProvider struct {
	providerName  string
	webhookSecret string
}

// NewHMACPaymentProvider 构造基于 HMAC-SHA256 验签的支付网关适配器。
func NewHMACPaymentProvider(name, secret string) *HMACPaymentProvider {
	return &HMACPaymentProvider{
		providerName:  strings.ToLower(strings.TrimSpace(name)),
		webhookSecret: strings.TrimSpace(secret),
	}
}

func (p *HMACPaymentProvider) Name() string { return p.providerName }

// ComputeSignature 生成规范的 hex HMAC-SHA256 签名（便于网关联调与测试）。
func (p *HMACPaymentProvider) ComputeSignature(payload []byte) string {
	mac := hmac.New(sha256.New, []byte(p.webhookSecret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func (p *HMACPaymentProvider) VerifyWebhook(payload []byte, signature string) (*PaymentWebhookEvent, error) {
	if p.webhookSecret == "" || strings.TrimSpace(signature) == "" {
		return nil, ErrInvalidPaymentSignature
	}
	sig := strings.TrimPrefix(strings.TrimSpace(signature), "sha256=")
	expected := p.ComputeSignature(payload)
	if !hmac.Equal([]byte(strings.ToLower(sig)), []byte(expected)) {
		return nil, ErrInvalidPaymentSignature
	}
	var ev PaymentWebhookEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil, fmt.Errorf("解析支付回调载荷失败: %w", err)
	}
	ev.Provider = p.providerName
	if strings.TrimSpace(ev.ExternalOrderID) == "" || strings.TrimSpace(ev.TenantID) == "" || ev.CreditsMicros <= 0 {
		return nil, errors.New("支付回调缺少必要字段（external_order_id / tenant_id / credits_micros）")
	}
	if strings.TrimSpace(ev.Currency) == "" {
		ev.Currency = "USD"
	}
	return &ev, nil
}

// PaymentRouter 管理所有注册的 PaymentProvider 并执行幂等入账闭环。
type PaymentRouter struct {
	billing   *Service
	mu        sync.RWMutex
	providers map[string]PaymentProvider
}

// NewPaymentRouter 构造统一支付路由器。
func NewPaymentRouter(billingSvc *Service) *PaymentRouter {
	return &PaymentRouter{
		billing:   billingSvc,
		providers: make(map[string]PaymentProvider),
	}
}

// Register 注册支付渠道实现。
func (r *PaymentRouter) Register(p PaymentProvider) {
	if r == nil || p == nil {
		return
	}
	r.mu.Lock()
	r.providers[strings.ToLower(strings.TrimSpace(p.Name()))] = p
	r.mu.Unlock()
}

// PaymentProcessResult 返回支付回调幂等处理结果。
type PaymentProcessResult struct {
	OrderID            string `json:"order_id"`
	AlreadyProcessed   bool   `json:"already_processed"`
	BalanceAfterMicros int64  `json:"balance_after_micros"`
}

// HandleWebhook 校验指定支付渠道的回调签名并幂等入账 Credits（重复投递绝不二次入账）。
func (r *PaymentRouter) HandleWebhook(ctx context.Context, providerName string, payload []byte, signature string) (*PaymentProcessResult, error) {
	r.mu.RLock()
	prov, ok := r.providers[strings.ToLower(strings.TrimSpace(providerName))]
	r.mu.RUnlock()
	if !ok {
		return nil, ErrUnknownPaymentProvider
	}
	ev, err := prov.VerifyWebhook(payload, signature)
	if err != nil {
		return nil, err
	}
	return r.ApplyPaidEvent(ctx, *ev)
}

// ApplyPaidEvent 幂等落库 payment_orders 并给目标租户账本入账 Credits（可用于 Webhook 回调或自部署兑换码充值）。
func (r *PaymentRouter) ApplyPaidEvent(ctx context.Context, ev PaymentWebhookEvent) (*PaymentProcessResult, error) {
	if r == nil || r.billing == nil {
		return nil, errors.New("计费服务未初始化")
	}
	provider := strings.ToLower(strings.TrimSpace(ev.Provider))
	extOrder := strings.TrimSpace(ev.ExternalOrderID)
	tenantID := strings.TrimSpace(ev.TenantID)
	if provider == "" || extOrder == "" || tenantID == "" || ev.CreditsMicros <= 0 {
		return nil, errors.New("无效的支付入账参数")
	}
	currency := strings.ToUpper(strings.TrimSpace(ev.Currency))
	if currency == "" {
		currency = "USD"
	}

	tenantCtx := tenant.WithContext(ctx, tenant.Context{TenantID: tenantID})
	if _, err := r.billing.EnsureAccount(tenantCtx); err != nil {
		return nil, err
	}

	// 1. 检查或幂等插入 payment_orders（唯一键 provider + external_order_id 防重入）。
	// 已存在的订单必须属于同一租户：入账幂等键是按租户唯一的，若放行其他租户复用同一订单号，
	// 同一笔付款会被分别记到两个租户的账本上。
	var orderID, existingStatus, existingTenant string
	//nolint:tenantsql // 支付订单幂等去重按 (provider, external_order_id) 全平台唯一键检索
	err := r.billing.platform.Raw().QueryRowContext(ctx, `
		SELECT id, status, tenant_id FROM payment_orders
		WHERE provider = ? AND external_order_id = ?
	`, provider, extOrder).Scan(&orderID, &existingStatus, &existingTenant)
	if err == nil {
		if existingTenant != tenantID {
			return nil, fmt.Errorf("订单 %s 已归属其他租户，不能重复入账", extOrder)
		}
		if existingStatus == "paid" {
			acc, aErr := r.billing.GetAccount(tenantCtx)
			bal := int64(0)
			if aErr == nil && acc != nil {
				bal = acc.AvailableBalanceMicros
			}
			return &PaymentProcessResult{
				OrderID:            orderID,
				AlreadyProcessed:   true,
				BalanceAfterMicros: bal,
			}, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	} else {
		orderID = database.NewUUIDv7Hex()
		nowStr := r.billing.nowFn().Format("2006-01-02 15:04:05.000000")
		_, err = r.billing.scoped.ExecContext(tenantCtx, `
			INSERT INTO payment_orders
				(id, tenant_id, provider, external_order_id, external_event_id, amount_micros, currency, credits_micros, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)
		`, orderID, tenantID, provider, extOrder, strings.TrimSpace(ev.ExternalEventID), ev.AmountMicros, currency, ev.CreditsMicros, nowStr, nowStr)
		if err != nil {
			return nil, fmt.Errorf("登记支付订单失败: %w", err)
		}
	}

	// 2. 幂等入账 Credits 账本（以 payment:<provider>:<external_order_id> 为唯一幂等键）。
	idemKey := fmt.Sprintf("payment:%s:%s", provider, extOrder)
	note := strings.TrimSpace(ev.Note)
	if note == "" {
		note = fmt.Sprintf("%s 订单充值 (%s)", provider, extOrder)
	}
	balAfter, alreadyCredited, err := r.billing.CreditTopUp(tenantCtx, ev.CreditsMicros, LedgerTypeTopUp, idemKey, orderID, note)
	if err != nil {
		return nil, err
	}

	// 3. 将订单状态推进为 paid。
	nowStr := r.billing.nowFn().Format("2006-01-02 15:04:05.000000")
	_, _ = r.billing.scoped.ExecContext(tenantCtx, `
		UPDATE payment_orders SET status = 'paid', updated_at = ?
		WHERE tenant_id = ? AND id = ?
	`, nowStr, tenantID, orderID)

	return &PaymentProcessResult{
		OrderID:            orderID,
		AlreadyProcessed:   alreadyCredited,
		BalanceAfterMicros: balAfter,
	}, nil
}
