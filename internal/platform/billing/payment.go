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
	nativeKind      string
	intentID        string
	checkoutClaim   string
	checkoutProduct string
	checkoutURL     string
	adjustmentID    string
	adjustmentAt    int64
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

// HMACPaymentProvider verifies normalized paid events from an operator-managed payment relay.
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
	if strings.TrimSpace(ev.ExternalOrderID) == "" || strings.TrimSpace(ev.ExternalEventID) == "" || ev.AmountMicros <= 0 {
		return nil, errors.New("支付回调缺少必要字段（external_order_id / external_event_id / amount_micros）")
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

func (r *PaymentRouter) hasProvider(name string) (PaymentProvider, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[name]
	return p, ok
}

func (r *PaymentRouter) StripeCheckoutEnabled() bool {
	p, _ := r.hasProvider(PaymentProviderStripe)
	_, ok := p.(*StripeCheckout)
	return ok
}

type CheckoutOrder struct {
	ID         string `json:"order_id"`
	ExternalID string `json:"external_order_id"`
	URL        string `json:"checkout_url,omitempty"`
	Status     string `json:"status,omitempty"`
}

var ErrInvalidQuote = errors.New("充值金额须为 1 至 10,000 美元，订单请求标识须为 16 至 64 字节")

func (r *PaymentRouter) CreateCheckout(ctx context.Context, provider, requestKey string, cents int64) (*CheckoutOrder, error) {
	return r.createCheckout(ctx, provider, requestKey, cents, nil)
}

func (r *PaymentRouter) createCheckout(ctx context.Context, provider, requestKey string, cents int64, plan *planQuote) (*CheckoutOrder, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	if cents < 100 || cents > 1_000_000 || len(requestKey) < 16 || len(requestKey) > 64 {
		return nil, ErrInvalidQuote
	}
	key := checkoutRequestDigest(tc.TenantID, provider, requestKey)
	p, ok := r.hasProvider(provider)
	if provider == PaymentProviderStripe {
		if stripe, native := p.(*StripeCheckout); native {
			return r.createStripeCheckout(ctx, stripe, key, cents, plan)
		}
		return r.stripeRelayCheckout(ctx, tc.TenantID, key, cents*10_000, plan, ok)
	}
	if !ok || provider == PaymentProviderRedeemCode {
		return nil, ErrUnknownPaymentProvider
	}
	if paddle, ok := p.(*PaddleCheckout); ok {
		if plan != nil {
			return r.createPaddleCheckout(ctx, paddle, key, cents, plan)
		}
		if paddle.relay == nil {
			return nil, ErrUnknownPaymentProvider
		}
	}
	if stars, ok := p.(*StarsCheckout); ok && stars.relay == nil {
		return nil, ErrUnknownPaymentProvider
	}
	id, err := r.recordQuote(ctx, provider, key, cents*10_000, plan)
	if err != nil {
		return nil, err
	}
	return &CheckoutOrder{ID: id, ExternalID: key}, nil
}

func checkoutRequestDigest(tenantID, provider, requestKey string) string {
	sum := sha256.Sum256([]byte(tenantID + "\\x00" + provider + "\\x00" + requestKey))
	return hex.EncodeToString(sum[:])
}

// PaymentProcessResult 返回支付回调幂等处理结果。
type PaymentProcessResult struct {
	OrderID            string `json:"order_id"`
	AlreadyProcessed   bool   `json:"already_processed"`
	BalanceAfterMicros int64  `json:"balance_after_micros"`
	ReviewRequired     bool   `json:"review_required,omitempty"`
}

// HandleWebhook 校验指定支付渠道的回调签名并幂等入账 Credits（重复投递绝不二次入账）。
func (r *PaymentRouter) HandleWebhook(ctx context.Context, providerName string, payload []byte, signature string) (*PaymentProcessResult, error) {
	r.mu.RLock()
	prov, ok := r.providers[strings.ToLower(strings.TrimSpace(providerName))]
	r.mu.RUnlock()
	if !ok {
		return nil, ErrUnknownPaymentProvider
	}
	return r.handleProviderWebhook(ctx, prov, payload, signature)
}

func (r *PaymentRouter) handleProviderWebhook(ctx context.Context, prov PaymentProvider, payload []byte, signature string) (*PaymentProcessResult, error) {
	ev, err := prov.VerifyWebhook(payload, signature)
	if err != nil {
		return nil, err
	}
	if ev == nil { // An authenticated provider event unrelated to a completed payment.
		return nil, nil
	}
	if stripe, ok := prov.(*StripeCheckout); ok {
		if ev.checkoutClaim != "" {
			if err := r.bindStripeWebhookClaim(ctx, ev); err != nil {
				return nil, err
			}
		}
		if ev.nativeKind != "" {
			return r.nativeEvent(ctx, stripe, ev)
		}
		if ev.intentID != "" {
			return r.settleOrderWithIntent(ctx, prov.Name(), ev.ExternalOrderID, ev.ExternalEventID, ev.AmountMicros, ev.Currency, "", ev.intentID)
		}
	}
	if paddle, ok := prov.(*PaddleCheckout); ok && ev.nativeKind != "" {
		return r.handlePaddleEvent(ctx, paddle, ev)
	}
	return r.settleOrder(ctx, prov.Name(), ev.ExternalOrderID, ev.ExternalEventID, ev.AmountMicros, ev.Currency, "")
}

var (
	ErrPaymentOrderNotFound = errors.New("支付订单不存在")
	ErrPaymentOrderMismatch = errors.New("支付事件与已登记订单不符")
)

// RecordOrder persists the server's quote before the checkout URL is released.
func (r *PaymentRouter) RecordOrder(ctx context.Context, provider, externalID string, amount int64) (string, error) {
	return r.recordQuote(ctx, provider, externalID, amount, nil)
}

func (r *PaymentRouter) recordQuote(ctx context.Context, provider, externalID string, amount int64, plan *planQuote) (string, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return "", err
	}
	if provider == "" || externalID == "" || len(externalID) > 128 || amount <= 0 {
		return "", ErrPaymentOrderMismatch
	}
	unlock := r.billing.lockIfSQLite()
	defer unlock()
	tx, err := r.billing.scoped.BeginTenantTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if r.billing.dialect == database.DialectMySQL {
		if err := r.requireCheckoutTenant(ctx, tx, tc.TenantID, false); err != nil {
			return "", err
		}
	}
	id, err := r.recordQuoteInTx(ctx, tx, tc.TenantID, provider, externalID, "USD", amount, plan)
	if err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func (r *PaymentRouter) recordQuoteInTx(ctx context.Context, tx *database.TenantTx, tid, provider, externalID, currency string, amount int64, plan *planQuote) (string, error) {
	if currency != "USD" && (currency != "XTR" || provider != PaymentProviderTelegramStars || plan == nil) {
		return "", ErrPaymentOrderMismatch
	}
	id := database.NewUUIDv7Hex()
	credits := amount
	if plan != nil {
		credits = 0
	}
	now := r.billing.nowFn().Format(callTimeLayout)
	insert := `INSERT INTO payment_orders
		(id, tenant_id, provider, external_order_id, external_event_id, amount_micros, currency, credits_micros, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, '', ?, ?, ?, 'pending', ?, ?)`
	if r.billing.dialect == database.DialectMySQL {
		insert += " ON DUPLICATE KEY UPDATE id=id"
	} else {
		insert += " ON CONFLICT(provider,external_order_id) DO NOTHING"
	}
	if _, err := tx.ExecContext(ctx, insert, id, tid, provider, externalID, amount, currency, credits, now, now); err != nil {
		return "", err
	}
	row, err := tx.QueryRowContext(ctx, `SELECT id, amount_micros, credits_micros, currency FROM payment_orders
		WHERE tenant_id=? AND provider=? AND external_order_id=?`+r.billing.forUpdateSuffix(), tid, provider, externalID)
	if err != nil {
		return "", err
	}
	var storedID, storedCurrency string
	var storedAmount, storedCredits int64
	if err = row.Scan(&storedID, &storedAmount, &storedCredits, &storedCurrency); errors.Is(err, sql.ErrNoRows) {
		return "", ErrPaymentOrderMismatch
	} else if err != nil {
		return "", err
	}
	if storedAmount != amount || storedCredits != credits || storedCurrency != currency {
		return "", ErrPaymentOrderMismatch
	}
	if plan != nil {
		if id == storedID {
			if _, err = tx.ExecContext(ctx, `INSERT INTO billing_plan_purchases (order_id,tenant_id,plan_code,months,monthly_grant_micros,grace_days,operator_id)
				VALUES(?,?,?,?,?,?,?)`, id, tid, plan.Code, plan.Months, plan.Grant, plan.Grace, plan.Operator); err != nil {
				return "", err
			}
		} else {
			row, err := tx.QueryRowContext(ctx, `SELECT plan_code,months FROM billing_plan_purchases WHERE tenant_id=? AND order_id=?`, tid, storedID)
			if err != nil {
				return "", err
			}
			var code string
			var months int
			if err := row.Scan(&code, &months); err != nil {
				return "", err
			}
			if plan.Code != code || plan.Months != months {
				return "", ErrPaymentOrderMismatch
			}
		}
	}
	return storedID, nil
}

// ApplyPaidEvent handles authenticated operator credits. Public callbacks can only settle existing orders.
func (r *PaymentRouter) ApplyPaidEvent(ctx context.Context, ev PaymentWebhookEvent) (*PaymentProcessResult, error) {
	if ev.Provider != PaymentProviderRedeemCode || ev.TenantID == "" || ev.CreditsMicros != ev.AmountMicros || ev.Currency != "USD" {
		return nil, ErrPaymentOrderMismatch
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: ev.TenantID})
	if _, err := r.RecordOrder(ctx, ev.Provider, ev.ExternalOrderID, ev.AmountMicros); err != nil {
		return nil, err
	}
	return r.settleOrder(ctx, ev.Provider, ev.ExternalOrderID, ev.ExternalOrderID, ev.AmountMicros, ev.Currency, ev.Note)
}

func (r *PaymentRouter) settleOrder(ctx context.Context, provider, externalID, eventID string, paid int64, currency, note string) (*PaymentProcessResult, error) {
	return r.settleOrderWithIntent(ctx, provider, externalID, eventID, paid, currency, note, "")
}

func (r *PaymentRouter) settleOrderWithIntent(ctx context.Context, provider, externalID, eventID string, paid int64, currency, note, intent string) (*PaymentProcessResult, error) {
	if externalID == "" || len(externalID) > 128 || eventID == "" || len(eventID) > 128 || paid <= 0 {
		return nil, ErrPaymentOrderMismatch
	}
	if intent != "" && (provider != PaymentProviderStripe || !validStripeID(intent, "pi_")) {
		return nil, ErrPaymentOrderMismatch
	}
	var tid string
	//nolint:tenantsql // Route the authenticated event through the globally unique provider order.
	err := r.billing.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id FROM payment_orders WHERE provider = ? AND external_order_id = ?`, provider, externalID).Scan(&tid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPaymentOrderNotFound
	}
	if err != nil {
		return nil, err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	unlock := r.billing.lockIfSQLite()
	defer unlock()
	var options *sql.TxOptions
	if r.billing.dialect == database.DialectMySQL {
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	tx, err := r.billing.scoped.BeginTenantTx(ctx, options)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	if r.billing.dialect == database.DialectMySQL {
		if err := r.lockPaymentTenant(ctx, tx, tid, false); err != nil {
			return nil, err
		}
	}
	result, err := r.settleOrderInTx(ctx, tx, tid, provider, externalID, eventID, paid, currency, note, false)
	if err != nil {
		return nil, err
	}
	if intent != "" && !result.ReviewRequired {
		if err = r.linkStripePaymentInTx(ctx, tx, tid, result.OrderID, intent); errors.Is(err, sql.ErrNoRows) {
			return nil, ErrPaymentOrderMismatch
		} else if err != nil {
			return nil, err
		}
	}
	return result, tx.Commit()
}

func (r *PaymentRouter) settleOrderInTx(ctx context.Context, tx *database.TenantTx, tid, provider, externalID, eventID string, paid int64, currency, note string, skipTerm bool) (*PaymentProcessResult, error) {
	closedAtColumn := "0"
	if r.billing.dialect == database.DialectMySQL {
		closedAtColumn = "retirement_closed_at"
	}
	row, err := tx.QueryRowContext(ctx, `SELECT id, external_order_id, amount_micros, currency, credits_micros, status, `+closedAtColumn+` FROM payment_orders
		WHERE tenant_id = ? AND provider = ? AND external_order_id = ?`+r.billing.forUpdateSuffix(), tid, provider, externalID)
	if err != nil {
		return nil, err
	}
	var id, canonicalID, unit, status string
	var expected, credits, closedAt int64
	if err := row.Scan(&id, &canonicalID, &expected, &unit, &credits, &status, &closedAt); err != nil {
		return nil, err
	}
	if externalID != canonicalID || paid != expected || !strings.EqualFold(currency, unit) || credits < 0 ||
		(credits != 0 && unit != "USD") {
		return nil, ErrPaymentOrderMismatch
	}
	if closedAt > 0 && (status == "pending" || status == "failed") {
		return r.retainLateRetirementPayment(ctx, tx, tid, id, provider, canonicalID, unit, paid)
	}
	if status == "failed" && provider == PaymentProviderStripe {
		status = "pending"
	} // A later authenticated success wins an out-of-order failure.
	if status != "pending" && status != "paid" {
		return nil, ErrPaymentOrderMismatch
	}
	if err := r.billing.ensureAccount(ctx, tx, tid); err != nil {
		return nil, err
	}
	// Replays for one order are valid. A provider event cannot settle a second order.
	insert := `INSERT INTO payment_event_receipts (tenant_id, provider, event_id, order_id) VALUES (?, ?, ?, ?)`
	if r.billing.dialect == database.DialectMySQL {
		insert += " ON DUPLICATE KEY UPDATE order_id = order_id"
	} else {
		insert += " ON CONFLICT(provider, event_id) DO NOTHING"
	}
	if _, err := tx.ExecContext(ctx, insert, tid, provider, eventID, id); err != nil {
		return nil, err
	}
	row, err = tx.QueryRowContext(ctx, `SELECT order_id FROM payment_event_receipts WHERE tenant_id = ? AND provider = ? AND event_id = ?`, tid, provider, eventID)
	if err != nil {
		return nil, err
	}
	var creditedOrder string
	if err := row.Scan(&creditedOrder); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPaymentOrderMismatch
	} else if err != nil {
		return nil, err
	}
	if creditedOrder != id {
		return nil, ErrPaymentOrderMismatch
	}

	if note == "" {
		note = fmt.Sprintf("%s 订单充值 (%s)", provider, externalID)
	}
	// Preserve the pre-migration ledger key for callbacks replayed after upgrade.
	ledgerKey := "payment:" + provider + ":" + externalID
	if len(ledgerKey) > 128 {
		digest := sha256.Sum256([]byte(ledgerKey))
		ledgerKey = "payment:sha256:" + hex.EncodeToString(digest[:])
	}
	var balance int64
	var duplicate bool
	if credits == 0 {
		duplicate = status == "paid"
		if !duplicate && !skipTerm {
			err = r.billing.activatePurchasedTerm(ctx, tx, tid, id)
		}
		if err == nil {
			row, readErr := tx.QueryRowContext(ctx, `SELECT available_balance_micros FROM billing_accounts WHERE tenant_id=?`, tid)
			if readErr != nil {
				return nil, readErr
			}
			if err := row.Scan(&balance); err != nil {
				return nil, err
			}
		}
	} else {
		balance, duplicate, err = r.billing.creditTopUpTx(ctx, tx, tid, credits, LedgerTypeTopUp, ledgerKey, id, note)
	}
	if err != nil {
		return nil, err
	}
	if status == "pending" {
		_, err = tx.ExecContext(ctx, `UPDATE payment_orders SET status='paid', external_event_id=?, updated_at=? WHERE tenant_id=? AND id=?`,
			eventID, r.billing.nowFn().UTC().Format("2006-01-02 15:04:05.000000"), tid, id)
		if err != nil {
			return nil, err
		}
		if provider != PaymentProviderStripe || !strings.HasPrefix(externalID, "auto_") {
			if err = r.billing.notice(ctx, tx, "payment_received", id, "payment:"+id, expected); err != nil {
				return nil, err
			}
		}
	} else if !duplicate {
		return nil, errors.New("已支付订单缺少原账本记录")
	}
	return &PaymentProcessResult{OrderID: id, AlreadyProcessed: duplicate, BalanceAfterMicros: balance}, nil
}
