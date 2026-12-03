// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

const starsMicros int64 = 1_000_000

var (
	starsInvoicePayload = regexp.MustCompile(`^stars_[a-f0-9]{64}$`)
	starsPlanCode       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
)

type StarsCheckout struct {
	botID          int64
	token, support string
	prices         map[string]map[string]int64
	api            *tg.DirectBotAPI
	relay          *HMACPaymentProvider
}

func NewStarsCheckout(token, priceJSON, support, relaySecret string, api *tg.DirectBotAPI) (*StarsCheckout, error) {
	p, err := NewStarsReceiptReceiver(token, support, relaySecret, api)
	if err != nil {
		return nil, err
	}
	prices := make(map[string]map[string]int64)
	if p.support == "" || json.Unmarshal([]byte(priceJSON), &prices) != nil || len(prices) == 0 {
		return nil, errors.New("Stars 需要主 Bot、套餐 XTR 报价和付款支持说明")
	}
	for code, terms := range prices {
		if code == "free" || !starsPlanCode.MatchString(code) || len(terms) == 0 {
			return nil, errors.New("Stars 套餐代码无效")
		}
		for months, amount := range terms {
			if (months != "1" && months != "12") || amount < 1 || amount > 1_000_000 {
				return nil, errors.New("Stars 套餐报价须为正整数，时长为一个月或十二个月")
			}
		}
	}
	p.prices = prices
	return p, nil
}

// NewStarsReceiptReceiver keeps already issued invoices bound to the Bot
// even when the operator pauses new checkout by removing the price settings.
func NewStarsReceiptReceiver(token, support, relaySecret string, api *tg.DirectBotAPI) (*StarsCheckout, error) {
	botID, ok := tg.BotIDFromToken(token)
	if !ok {
		return nil, errors.New("Stars 需要有效的主 Bot")
	}
	if api == nil {
		api = tg.NewDirectBotAPI()
	}
	support = strings.TrimSpace(support)
	if len(support) > 2000 || !utf8.ValidString(support) || strings.ContainsRune(support, '\x00') {
		support = ""
	}
	p := &StarsCheckout{botID: botID, token: token, support: support, api: api}
	if strings.TrimSpace(relaySecret) != "" {
		p.relay = NewHMACPaymentProvider(PaymentProviderTelegramStars, relaySecret)
	}
	return p, nil
}

func (*StarsCheckout) Name() string { return PaymentProviderTelegramStars }

func (p *StarsCheckout) VerifyWebhook(payload []byte, signature string) (*PaymentWebhookEvent, error) {
	if p.relay == nil {
		return nil, ErrInvalidPaymentSignature
	}
	ev, err := p.relay.VerifyWebhook(payload, signature)
	if err == nil && (starsInvoicePayload.MatchString(ev.ExternalOrderID) || !strings.EqualFold(ev.Currency, "USD")) {
		return nil, ErrInvalidPaymentSignature
	}
	return ev, err
}

func (r *PaymentRouter) starsCheckout() *StarsCheckout {
	provider, _ := r.hasProvider(PaymentProviderTelegramStars)
	p, _ := provider.(*StarsCheckout)
	return p
}

func (r *PaymentRouter) StarsPrices() map[string]map[string]int64 {
	p := r.starsCheckout()
	if p == nil {
		return nil
	}
	return p.prices
}

func (r *PaymentRouter) HasStarsReceiver(botID int64) bool {
	p := r.starsCheckout()
	return p != nil && p.botID == botID
}

func (r *PaymentRouter) StarsSupport(botID int64) string {
	p := r.starsCheckout()
	if p == nil || p.botID != botID {
		return ""
	}
	return p.support
}

func validStarsLink(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 512 && u.Scheme == "https" && u.Host == "t.me" &&
		u.User == nil && u.Fragment == "" && u.RawQuery == "" &&
		(strings.HasPrefix(u.Path, "/$") && len(u.Path) > 2 || strings.HasPrefix(u.Path, "/invoice/") && len(u.Path) > 9)
}

func (p *StarsCheckout) invoice(ctx context.Context, payload string, amount int64, plan *planQuote) (string, error) {
	var link string
	err := p.api.CallMethodOnce(ctx, p.token, "createInvoiceLink", map[string]any{
		"title":       "Sakura-Bot",
		"description": fmt.Sprintf("Sakura-Bot %s (%d months)", plan.Code, plan.Months),
		"payload":     payload, "currency": "XTR", "provider_token": "",
		"prices": []map[string]any{{"label": "Sakura-Bot", "amount": amount}},
	}, &link)
	if err != nil {
		return "", err
	}
	if !validStarsLink(link) {
		return "", errors.New("Telegram 发票链接无效")
	}
	return link, nil
}

func (r *PaymentRouter) CreateStarsPlanCheckout(ctx context.Context, requestKey, code string, months int, expectedCents, expectedStars int64) (*CheckoutOrder, error) {
	p := r.starsCheckout()
	if p == nil || len(p.prices) == 0 {
		return nil, ErrUnknownPaymentProvider
	}
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	amount := p.prices[code][fmt.Sprint(months)]
	if amount == 0 || amount != expectedStars || len(requestKey) < 16 || len(requestKey) > 64 {
		return nil, ErrPlanQuote
	}
	plan, err := r.quotePlan(ctx, code, months, expectedCents)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s", p.botID, tc.TenantID, requestKey)))
	payload := "stars_" + hex.EncodeToString(digest[:])
	claim := database.NewUUIDv7Hex()
	order := CheckoutOrder{ExternalID: payload}
	s := r.billing
	var owned bool
	err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		status, err := s.lockCheckoutTenant(ctx, tx, tc.TenantID)
		if err != nil {
			return err
		}
		if status != string(tenant.TenantStatusActive) {
			return ErrCheckoutPending
		}
		order.ID, err = r.recordQuoteInTx(ctx, tx, tc.TenantID, p.Name(), payload, "XTR", amount*starsMicros, plan)
		if err != nil {
			return err
		}
		insert := `INSERT INTO billing_stars_checkouts(order_id,tenant_id,bot_id,invoice_payload) VALUES(?,?,?,?)`
		if s.dialect == database.DialectMySQL {
			insert += " ON DUPLICATE KEY UPDATE order_id=order_id"
		} else {
			insert += " ON CONFLICT(order_id) DO NOTHING"
		}
		if _, err = tx.ExecContext(ctx, insert, order.ID, tc.TenantID, p.botID, payload); err != nil {
			return err
		}
		row, err := tx.QueryRowContext(ctx, `SELECT checkout_url FROM billing_stars_checkouts WHERE tenant_id=? AND order_id=?`+s.forUpdateSuffix(), tc.TenantID, order.ID)
		if err != nil {
			return err
		}
		if err = row.Scan(&order.URL); err != nil {
			return err
		}
		if order.URL != "" {
			if !validStarsLink(order.URL) {
				return ErrPaymentOrderMismatch
			}
			return nil
		}
		now := s.nowFn().Unix()
		lease, err := tx.ExecContext(ctx, `UPDATE billing_stars_checkouts SET link_claim=?,link_until=?
			WHERE tenant_id=? AND order_id=? AND checkout_url='' AND link_until<=?`, claim, now+45, tc.TenantID, order.ID, now)
		if err != nil {
			return err
		}
		n, err := lease.RowsAffected()
		owned = n == 1
		return err
	})
	if err != nil {
		return nil, err
	}
	if order.URL != "" {
		return &order, nil
	}
	if !owned {
		return nil, ErrCheckoutPending
	}

	// An invoice URL is unusable until disclosed. A lost response may be
	// recreated after releasing its claim; the payload can authorize one payer.
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), 18*time.Second)
	defer cancel()
	order.URL, err = p.invoice(work, payload, amount, plan)
	save, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err != nil {
		order.URL = ""
	}
	persist := s.scoped.WithTenantTx(save, nil, func(tx *database.TenantTx) error {
		status, dbErr := s.lockCheckoutTenant(save, tx, tc.TenantID)
		if dbErr != nil {
			return dbErr
		}
		if status != string(tenant.TenantStatusActive) {
			order.URL = ""
		}
		res, dbErr := tx.ExecContext(save, `UPDATE billing_stars_checkouts SET checkout_url=?,link_claim='',link_until=0
			WHERE tenant_id=? AND order_id=? AND link_claim=? AND checkout_url=''`, order.URL, tc.TenantID, order.ID, claim)
		if dbErr != nil {
			return dbErr
		}
		if n, dbErr := res.RowsAffected(); dbErr != nil || n != 1 {
			return errors.Join(ErrCheckoutPending, dbErr)
		}
		return nil
	})
	if err != nil || persist != nil {
		return nil, errors.Join(err, persist)
	}
	if order.URL == "" {
		return nil, ErrCheckoutPending
	}
	return &order, nil
}
