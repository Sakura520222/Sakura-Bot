package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// StripeCheckout uses hosted Checkout for one-time USD wallet payments.
type StripeCheckout struct {
	secret, webhookSecret, returnURL string
	httpClient                       *http.Client
	now                              func() time.Time
}

func NewStripeCheckout(secret, webhookSecret, returnURL string) (*StripeCheckout, error) {
	u, err := url.ParseRequestURI(returnURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.TrimSpace(secret) == "" || strings.TrimSpace(webhookSecret) == "" {
		return nil, errors.New("Stripe Checkout requires API and signing keys and an HTTPS return URL")
	}
	return &StripeCheckout{secret: strings.TrimSpace(secret), webhookSecret: strings.TrimSpace(webhookSecret), returnURL: returnURL,
		httpClient: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, now: time.Now}, nil
}

func (*StripeCheckout) Name() string { return PaymentProviderStripe }

func (p *StripeCheckout) create(ctx context.Context, cents int64, key, label, product string) (string, string, error) {
	form := url.Values{
		"mode": {"payment"}, "success_url": {p.returnURL}, "cancel_url": {p.returnURL},
		"line_items[0][quantity]": {"1"}, "line_items[0][price_data][currency]": {"usd"},
		"line_items[0][price_data][unit_amount]":        {strconv.FormatInt(cents, 10)},
		"line_items[0][price_data][product_data][name]": {label},
		"metadata[sakura_product]":                      {product}, "adaptive_pricing[enabled]": {"false"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.stripe.com/v1/checkout/sessions", strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", err
	}
	req.SetBasicAuth(p.secret, "")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Idempotency-Key", key)
	res, err := p.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("访问 Stripe 失败: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("Stripe Checkout 响应 HTTP %d", res.StatusCode)
	}
	var session struct{ ID, URL string }
	if err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&session); err != nil {
		return "", "", err
	}
	link, err := url.Parse(session.URL)
	if err != nil || link.Scheme != "https" || link.Host != "checkout.stripe.com" || link.User != nil || !strings.HasPrefix(session.ID, "cs_") {
		return "", "", errors.New("无效的 Stripe Checkout 会话")
	}
	return session.ID, session.URL, nil
}

func (p *StripeCheckout) VerifyWebhook(payload []byte, header string) (*PaymentWebhookEvent, error) {
	var stamp string
	var signatures []string
	for _, field := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(field), "=")
		switch k {
		case "t":
			stamp = v
		case "v1":
			signatures = append(signatures, v)
		}
	}
	ts, err := strconv.ParseInt(stamp, 10, 64)
	now := p.now().Unix()
	if err != nil || ts < now-300 || ts > now+300 {
		return nil, ErrInvalidPaymentSignature
	}
	mac := hmac.New(sha256.New, []byte(p.webhookSecret))
	mac.Write([]byte(stamp + "."))
	mac.Write(payload)
	matched := false
	for _, raw := range signatures {
		sig, err := hex.DecodeString(raw)
		if err == nil && hmac.Equal(sig, mac.Sum(nil)) {
			matched = true
			break
		}
	}
	if !matched {
		return nil, ErrInvalidPaymentSignature
	}

	var ev struct {
		ID, Type string
		Data     struct {
			Object struct {
				ID, Mode, Currency string
				PaymentStatus      string `json:"payment_status"`
				AmountTotal        int64  `json:"amount_total"`
				Metadata           struct {
					Product string `json:"sakura_product"`
				}
			}
		}
	}
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil, err
	}
	session := ev.Data.Object
	if ev.Type != "checkout.session.completed" && ev.Type != "checkout.session.async_payment_succeeded" {
		return nil, nil
	}
	if (session.Metadata.Product != "wallet" && session.Metadata.Product != "subscription_term") || session.Mode != "payment" || session.PaymentStatus != "paid" {
		return nil, nil
	}
	if ev.ID == "" || session.Currency != "usd" || session.AmountTotal < 100 || session.AmountTotal > 1_000_000 || !strings.HasPrefix(session.ID, "cs_") {
		return nil, ErrPaymentOrderMismatch
	}
	return &PaymentWebhookEvent{Provider: p.Name(), ExternalOrderID: session.ID, ExternalEventID: ev.ID, AmountMicros: session.AmountTotal * 10_000, Currency: "USD"}, nil
}
