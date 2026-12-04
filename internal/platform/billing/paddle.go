// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type PaddleConfig struct {
	APIKey, WebhookSecret, ProductID, CheckoutURL, Environment, RelaySecret string
}

type PaddleCheckout struct {
	apiKey, webhookSecret, productID, apiOrigin string
	checkoutURL                                 *url.URL
	client                                      *http.Client
	now                                         func() time.Time
	relay                                       *HMACPaymentProvider
}

var (
	paddleProductID     = regexp.MustCompile(`^pro_[a-z0-9]{26}$`)
	paddleTransactionID = regexp.MustCompile(`^txn_[a-z0-9]{26}$`)
	paddleEventID       = regexp.MustCompile(`^evt_[a-z0-9]{26}$`)
	paddleAdjustmentID  = regexp.MustCompile(`^adj_[a-z0-9]{26}$`)
	paddleCheckoutClaim = regexp.MustCompile(`^[a-f0-9]{32}$`)
	errPaddleRejected   = errors.New("Paddle 未创建交易")
	ErrCheckoutPending  = errors.New("支付渠道正在确认此订单，请稍后重试")
)

func NewPaddleCheckout(c PaddleConfig) (*PaddleCheckout, error) {
	apiOrigin := "https://api.paddle.com"
	switch c.Environment {
	case "", "live":
	case "sandbox":
		apiOrigin = "https://sandbox-api.paddle.com"
	default:
		return nil, errors.New("PADDLE_ENVIRONMENT 须为 live 或 sandbox")
	}
	link, err := url.Parse(c.CheckoutURL)
	if err != nil || link.Scheme != "https" || link.Hostname() == "" || link.User != nil || link.Fragment != "" || link.RawQuery != "" {
		return nil, errors.New("PADDLE_CHECKOUT_URL 须为已批准的 HTTPS 结账链接")
	}
	if strings.TrimSpace(c.APIKey) == "" || strings.TrimSpace(c.WebhookSecret) == "" || !paddleProductID.MatchString(c.ProductID) {
		return nil, errors.New("Paddle API 密钥、回调密钥或产品 ID 未配置")
	}
	p := &PaddleCheckout{
		apiKey: c.APIKey, webhookSecret: c.WebhookSecret, productID: c.ProductID, apiOrigin: apiOrigin, checkoutURL: link,
		now: time.Now, client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	if c.RelaySecret != "" {
		p.relay = NewHMACPaymentProvider(PaymentProviderPaddle, c.RelaySecret)
	}
	return p, nil
}

func (*PaddleCheckout) Name() string { return PaymentProviderPaddle }

func (p *PaddleCheckout) validCheckoutURL(raw, transaction string) bool {
	if len(raw) > 1024 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, p.checkoutURL.Host) ||
		u.EscapedPath() != p.checkoutURL.EscapedPath() || u.User != nil || u.Fragment != "" {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	return err == nil && len(query["_ptxn"]) == 1 && query.Get("_ptxn") == transaction
}

func (p *PaddleCheckout) create(ctx context.Context, cents int64, claim string, plan *planQuote) (string, string, error) {
	label := fmt.Sprintf("Sakura-Bot %s (%d months)", plan.Code, plan.Months)
	item := map[string]any{
		"quantity": 1,
		"price": map[string]any{
			"name": label, "description": label, "product_id": p.productID,
			"billing_cycle": nil, "trial_period": nil, "tax_mode": "internal",
			"unit_price": map[string]string{"amount": strconv.FormatInt(cents, 10), "currency_code": "USD"},
			"quantity":   map[string]int{"minimum": 1, "maximum": 1},
		},
	}
	body, err := json.Marshal(map[string]any{
		"items": []any{item}, "currency_code": "USD", "collection_mode": "automatic",
		"checkout":    map[string]string{"url": p.checkoutURL.String()},
		"custom_data": map[string]string{"sakura_checkout": claim},
	})
	if err != nil {
		return "", "", err
	}
	var output struct {
		Data struct {
			ID, Status   string
			CurrencyCode string `json:"currency_code"`
			Checkout     struct{ URL string }
		}
	}
	if err := p.request(ctx, http.MethodPost, "/transactions", bytes.NewReader(body), &output); err != nil {
		return "", "", err
	}
	t := output.Data
	if !paddleTransactionID.MatchString(t.ID) || t.CurrencyCode != "USD" ||
		(t.Status != "draft" && t.Status != "ready") || !p.validCheckoutURL(t.Checkout.URL, t.ID) {
		return "", "", errors.New("Paddle 返回的交易资料不完整")
	}
	return t.ID, t.Checkout.URL, nil
}

func (p *PaddleCheckout) request(ctx context.Context, method, path string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, p.apiOrigin+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	req.Header.Set("Paddle-Version", "1")
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("Paddle 请求失败: %w", err)
	}
	defer response.Body.Close() //nolint:errcheck
	if code := response.StatusCode; code < 200 || code >= 300 {
		switch code {
		case 400, 401, 403, 404, 422, 429:
			return fmt.Errorf("%w: HTTP %d", errPaddleRejected, code)
		default:
			return fmt.Errorf("Paddle 交易状态待确认: HTTP %d", code)
		}
	}
	return json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(out)
}

func (p *PaddleCheckout) signed(payload []byte, signature string) bool {
	var ts string
	var signatures []string
	for _, part := range strings.Split(signature, ";") {
		key, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return false
		}
		switch key {
		case "ts":
			if ts != "" {
				return false
			}
			ts = val
		case "h1":
			signatures = append(signatures, val)
		}
	}
	parsed, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	age := p.now().Sub(time.Unix(parsed, 0))
	if age > 5*time.Second || age < -5*time.Second {
		return false
	}
	mac := hmac.New(sha256.New, []byte(p.webhookSecret))
	_, _ = io.WriteString(mac, ts+":")
	_, _ = mac.Write(payload)
	expected := mac.Sum(nil)
	for _, s := range signatures {
		bytes, err := hex.DecodeString(s)
		if err == nil && hmac.Equal(bytes, expected) {
			return true
		}
	}
	return false
}

func (p *PaddleCheckout) VerifyWebhook(payload []byte, signature string) (*PaymentWebhookEvent, error) {
	if !strings.Contains(signature, "ts=") && !strings.Contains(signature, "h1=") && p.relay != nil {
		event, err := p.relay.VerifyWebhook(payload, signature)
		if err == nil && paddleTransactionID.MatchString(event.ExternalOrderID) {
			return nil, ErrInvalidPaymentSignature
		}
		return event, err
	}
	if !p.signed(payload, signature) {
		return nil, ErrInvalidPaymentSignature
	}
	var output struct {
		ID   string `json:"event_id"`
		Kind string `json:"event_type"`
		Data struct {
			ID, Status, Action string
			TransactionID      string    `json:"transaction_id"`
			UpdatedAt          time.Time `json:"updated_at"`
			CurrencyCode       string    `json:"currency_code"`
			Totals             struct {
				Total        string `json:"total"`
				CurrencyCode string `json:"currency_code"`
			} `json:"totals"`
			Checkout   struct{ URL string }
			CustomData struct {
				Claim string `json:"sakura_checkout"`
			} `json:"custom_data"`
			Details struct {
				Totals struct {
					GrandTotal string `json:"grand_total"`
					Balance    string
				}
			}
		}
	}
	if err := json.Unmarshal(payload, &output); err != nil {
		return nil, err
	}
	if output.Kind == "adjustment.created" || output.Kind == "adjustment.updated" {
		a := output.Data
		if !paddleCashAdjustment(a.Action) {
			return nil, nil
		}
		if !paddleEventID.MatchString(output.ID) || !paddleTransactionID.MatchString(a.TransactionID) ||
			!paddleAdjustmentID.MatchString(a.ID) || a.UpdatedAt.IsZero() {
			return nil, ErrPaymentOrderMismatch
		}
		event := &PaymentWebhookEvent{
			Provider: p.Name(), ExternalOrderID: a.TransactionID, ExternalEventID: output.ID,
			nativeKind: "paddle_adjustment", adjustmentID: a.ID, adjustmentAt: a.UpdatedAt.UnixMicro(),
		}
		if a.Status == "approved" && a.CurrencyCode == "USD" && a.Totals.CurrencyCode == "USD" {
			cents, err := strconv.ParseInt(a.Totals.Total, 10, 64)
			if err == nil && cents > 0 && cents <= 1_000_000 {
				// A reversal is a separate adjustment, not the original
				// chargeback's later "reversed" status.
				var kind string
				switch a.Action {
				case "refund":
					kind = "refund"
				case "chargeback":
					kind = "dispute"
				case "chargeback_reverse":
					kind = "dispute_reversal"
				}
				if kind != "" {
					event.nativeKind = "paddle_adjustment:" + kind
					event.Currency, event.AmountMicros = "USD", cents*10_000
				}
			}
		}
		return event, nil
	}
	if output.Kind != "transaction.created" && output.Kind != "transaction.completed" {
		return nil, nil
	}
	t := output.Data
	event := &PaymentWebhookEvent{
		Provider: p.Name(), ExternalOrderID: t.ID, ExternalEventID: output.ID, Currency: "USD",
		nativeKind: output.Kind, checkoutClaim: t.CustomData.Claim, checkoutURL: t.Checkout.URL,
	}
	if !paddleCheckoutClaim.MatchString(event.checkoutClaim) {
		event.checkoutClaim = ""
	}
	if output.Kind == "transaction.created" {
		if event.checkoutClaim == "" {
			return nil, nil
		}
		if !paddleTransactionID.MatchString(t.ID) || t.CurrencyCode != "USD" ||
			(t.Status != "draft" && t.Status != "ready") || !p.validCheckoutURL(t.Checkout.URL, t.ID) {
			return nil, ErrPaymentOrderMismatch
		}
		return event, nil
	}
	cents, err := strconv.ParseInt(t.Details.Totals.GrandTotal, 10, 64)
	if err != nil || cents < 100 || cents > 1_000_000 || t.CurrencyCode != "USD" ||
		t.Status != "completed" || t.Details.Totals.Balance != "0" || !paddleTransactionID.MatchString(t.ID) || !paddleEventID.MatchString(output.ID) {
		return nil, ErrPaymentOrderMismatch
	}
	event.AmountMicros = cents * 10_000
	return event, nil
}

func (r *PaymentRouter) PaddleCheckoutEnabled() bool {
	p, _ := r.hasProvider(PaymentProviderPaddle)
	_, ok := p.(*PaddleCheckout)
	return ok
}

func (s *Service) lockCheckoutTenant(ctx context.Context, tx *database.TenantTx, tid string) (string, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT status,id AS tenant_id FROM tenants WHERE id=?`+s.forUpdateSuffix(), tid)
	if err != nil {
		return "", err
	}
	var status, owner string
	if err = row.Scan(&status, &owner); errors.Is(err, sql.ErrNoRows) {
		return "", ErrCheckoutPending
	} else if err != nil {
		return "", err
	}
	if owner != tid {
		return "", ErrCheckoutPending
	}
	return status, nil
}

func (p *PaddleCheckout) checkoutResult(order CheckoutOrder, active bool) (*CheckoutOrder, error) {
	if !paddleTransactionID.MatchString(order.ExternalID) {
		return nil, ErrPaymentOrderMismatch
	}
	switch order.Status {
	case "paid", "failed", "cancelled":
		order.URL = ""
	case "pending":
		if !active {
			return nil, ErrCheckoutPending
		}
		if !p.validCheckoutURL(order.URL, order.ExternalID) {
			return nil, ErrPaymentOrderMismatch
		}
		order.Status = ""
	default:
		return nil, ErrPaymentOrderMismatch
	}
	return &order, nil
}

// The persisted claim precedes the single external POST. An ambiguous response
// retains its claim, since Paddle has no API idempotency header for creates.
func (r *PaymentRouter) createPaddleCheckout(ctx context.Context, p *PaddleCheckout, key string, cents int64, plan *planQuote) (*CheckoutOrder, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	// Complete the durable handoff even if the browser goes away.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 23*time.Second)
	defer cancel()
	amount := cents * 10_000
	claim := database.NewUUIDv7Hex()
	if existing, err := r.reservePaddleCheckout(ctx, p, tc.TenantID, key, claim, amount, plan); err != nil || existing != nil {
		return existing, err
	}

	external, checkout, err := p.create(ctx, cents, claim, plan)
	if err != nil {
		if errors.Is(err, errPaddleRejected) {
			_, cleanup := r.billing.scoped.ExecContext(ctx, `DELETE FROM billing_paddle_checkouts WHERE tenant_id=? AND request_key=? AND claim=? AND order_id=''`, tc.TenantID, key, claim)
			return nil, errors.Join(err, cleanup)
		}
		return nil, errors.Join(ErrCheckoutPending, err)
	}
	return r.finishPaddleCheckout(ctx, p, tc.TenantID, claim, external, checkout, amount, false)
}

func (r *PaymentRouter) reservePaddleCheckout(ctx context.Context, p *PaddleCheckout, tid, key, claim string, amount int64, plan *planQuote) (*CheckoutOrder, error) {
	s := r.billing
	unlock := s.lockIfSQLite()
	defer unlock()
	var result *CheckoutOrder
	err := s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		status, err := s.lockCheckoutTenant(ctx, tx, tid)
		if err != nil {
			return err
		}
		active := status == string(tenant.TenantStatusActive)
		var order CheckoutOrder
		var storedAmount int64
		var code string
		var months int
		row, err := tx.QueryRowContext(ctx, `SELECT c.amount_micros,c.plan_code,c.months,c.order_id,c.transaction_id,c.checkout_url,COALESCE(o.status,'')
			FROM billing_paddle_checkouts c LEFT JOIN payment_orders o ON o.tenant_id=c.tenant_id AND o.id=c.order_id
			WHERE c.tenant_id=? AND c.request_key=?`+s.forUpdateSuffix(), tid, key)
		if err != nil {
			return err
		}
		err = row.Scan(&storedAmount, &code, &months, &order.ID, &order.ExternalID, &order.URL, &order.Status)
		if !errors.Is(err, sql.ErrNoRows) {
			if err != nil {
				return err
			}
			if storedAmount != amount || code != plan.Code || months != plan.Months {
				return ErrPaymentOrderMismatch
			}
			if order.ID == "" {
				return ErrCheckoutPending
			}
			result, err = p.checkoutResult(order, active)
			return err
		}
		if !active {
			return ErrCheckoutPending
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO billing_paddle_checkouts(tenant_id,request_key,claim,amount_micros,plan_code,months,monthly_grant_micros,grace_days,order_id,transaction_id,checkout_url,created_at)
			VALUES(?,?,?,?,?,?,?,?,'','','',?)`, tid, key, claim, amount, plan.Code, plan.Months, plan.Grant, plan.Grace, s.nowFn().Format(callTimeLayout))
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (r *PaymentRouter) finishPaddleCheckout(ctx context.Context, p *PaddleCheckout, tid, claim, external, checkout string, observedAmount int64, webhook bool) (*CheckoutOrder, error) {
	unlock := r.billing.lockIfSQLite()
	defer unlock()
	tx, err := r.billing.scoped.BeginTenantTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	status, err := r.billing.lockCheckoutTenant(ctx, tx, tid)
	if err != nil {
		return nil, err
	}
	active := status == string(tenant.TenantStatusActive)
	if !active && status != "cooling" {
		return nil, ErrCheckoutPending
	}
	// SQLite checkout fixtures use the legacy claim schema.
	closedAtColumn := "0"
	if r.billing.dialect == database.DialectMySQL {
		closedAtColumn = "c.retirement_closed_at"
	}
	row, err := tx.QueryRowContext(ctx, `SELECT c.amount_micros,c.plan_code,c.months,c.monthly_grant_micros,c.grace_days,c.order_id,c.transaction_id,c.checkout_url,COALESCE(o.status,''),`+closedAtColumn+`
		FROM billing_paddle_checkouts c LEFT JOIN payment_orders o ON o.tenant_id=c.tenant_id AND o.id=c.order_id
		WHERE c.tenant_id=? AND c.claim=?`+r.billing.forUpdateSuffix(), tid, claim)
	if err != nil {
		return nil, err
	}
	var amount, closedAt int64
	var plan planQuote
	var order CheckoutOrder
	if err = row.Scan(&amount, &plan.Code, &plan.Months, &plan.Grant, &plan.Grace, &order.ID, &order.ExternalID, &order.URL, &order.Status, &closedAt); err != nil {
		return nil, err
	}
	if observedAmount != 0 && observedAmount != amount {
		return nil, ErrPaymentOrderMismatch
	}
	if order.ID != "" {
		if order.ExternalID != external {
			return nil, ErrPaymentOrderMismatch
		}
	} else {
		if closedAt > 0 || !paddleTransactionID.MatchString(external) || !p.validCheckoutURL(checkout, external) {
			return nil, ErrPaymentOrderMismatch
		}
		id, err := r.recordQuoteInTx(ctx, tx, tid, p.Name(), external, "USD", amount, &plan)
		if err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE billing_paddle_checkouts SET order_id=?,transaction_id=?,checkout_url=? WHERE tenant_id=? AND claim=?`,
			id, external, checkout, tid, claim); err != nil {
			return nil, err
		}
		order = CheckoutOrder{ID: id, ExternalID: external, URL: checkout, Status: "pending"}
	}
	// Preserve the provider identity for reconciliation even if the tenant
	// entered cooling while the provider request was in flight.
	if err = tx.Commit(); err != nil || webhook {
		return nil, err
	}
	return p.checkoutResult(order, active)
}

func (r *PaymentRouter) handlePaddleEvent(ctx context.Context, p *PaddleCheckout, ev *PaymentWebhookEvent) (*PaymentProcessResult, error) {
	retiredKind, terminal := strings.CutPrefix(ev.nativeKind, "paddle_adjustment:")
	if ev.nativeKind == "paddle_adjustment" || terminal {
		if err := r.enqueuePaddleAdjustment(ctx, ev); !errors.Is(err, ErrPaymentOrderNotFound) {
			return nil, err
		}
		if !terminal {
			return nil, nil
		}
		return nil, r.retainRetiredPaddleEvent(ctx, ev, retiredKind)
	}
	if ev.checkoutClaim != "" {
		var tid string
		// A signed event supplies a server-created opaque claim. Only the
		// existing local reservation can identify the tenant and plan.
		//nolint:tenantsql // Resolve a unique provider checkout claim before establishing tenant scope.
		err := r.billing.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id FROM billing_paddle_checkouts WHERE claim=?`, ev.checkoutClaim).Scan(&tid)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			scoped := tenant.WithContext(ctx, tenant.Context{TenantID: tid})
			if _, err = r.finishPaddleCheckout(scoped, p, tid, ev.checkoutClaim, ev.ExternalOrderID, ev.checkoutURL, ev.AmountMicros, true); err != nil {
				return nil, err
			}
		}
	}
	if ev.nativeKind == "transaction.created" {
		return nil, nil
	}
	result, err := r.settleOrder(ctx, p.Name(), ev.ExternalOrderID, ev.ExternalEventID, ev.AmountMicros, ev.Currency, "")
	if errors.Is(err, ErrPaymentOrderNotFound) {
		return nil, r.retainRetiredPaddleEvent(ctx, ev, "paid")
	}
	return result, err
}

func (r *PaymentRouter) retainRetiredPaddleEvent(ctx context.Context, ev *PaymentWebhookEvent, kind string) error {
	_, err := r.recordRetiredEvent(ctx, retiredPaymentEvent{
		Provider: PaymentProviderPaddle, Kind: kind, EventID: ev.ExternalEventID,
		Currency: ev.Currency, AmountMicros: ev.AmountMicros,
		References: []retiredPaymentReference{{Kind: "transaction", ID: ev.ExternalOrderID}},
	})
	return err
}
