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
	"regexp"
	"strconv"
	"strings"
	"time"
)

var stripeRelayOrderID = regexp.MustCompile(`^[a-f0-9]{64}$`)
var errStripeCreateNoRetry = errors.New("Stripe Checkout request cannot be retried")

// StripeCheckout uses hosted Checkout for one-time USD wallet payments.
type StripeCheckout struct {
	secret, webhookSecret, returnURL string
	httpClient                       *http.Client
	now                              func() time.Time
	relay                            *HMACPaymentProvider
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

// WithRelaySecret keeps pending relay checkouts verifiable after native activation.
func (p *StripeCheckout) WithRelaySecret(secret string) *StripeCheckout {
	if secret = strings.TrimSpace(secret); secret != "" {
		p.relay = NewHMACPaymentProvider(PaymentProviderStripe, secret)
	}
	return p
}

// HandleStripeWebhook uses the signature scheme selected by the HTTP header.
// Relay checkout IDs are the server's hex quote digest, never a native ID.
func (r *PaymentRouter) HandleStripeWebhook(ctx context.Context, payload []byte, signature string, native bool) (*PaymentProcessResult, error) {
	provider, ok := r.hasProvider(PaymentProviderStripe)
	if !ok {
		return nil, ErrUnknownPaymentProvider
	}
	checkout, hasNative := provider.(*StripeCheckout)
	if native {
		if !hasNative {
			return nil, ErrInvalidPaymentSignature
		}
		return r.handleProviderWebhook(ctx, checkout, payload, signature)
	}
	if hasNative {
		if checkout.relay == nil {
			return nil, ErrInvalidPaymentSignature
		}
		provider = checkout.relay
	}
	event, err := provider.VerifyWebhook(payload, signature)
	if err != nil || event == nil {
		return nil, err
	}
	if !stripeRelayOrderID.MatchString(event.ExternalOrderID) {
		return nil, ErrInvalidPaymentSignature
	}
	result, err := r.settleOrder(ctx, PaymentProviderStripe, event.ExternalOrderID, event.ExternalEventID, event.AmountMicros, event.Currency, "")
	if errors.Is(err, ErrPaymentOrderNotFound) {
		return nil, r.recordRetiredStripePaid(ctx, event, []retiredPaymentReference{{Kind: "relay_order", ID: event.ExternalOrderID}})
	}
	return result, err
}

func (r *PaymentRouter) handleNativeStripeWebhook(ctx context.Context, p *StripeCheckout, ev *PaymentWebhookEvent) (*PaymentProcessResult, error) {
	if ev.checkoutClaim != "" {
		if err := r.bindStripeWebhookClaim(ctx, ev); err != nil {
			if errors.Is(err, ErrPaymentOrderNotFound) && ev.nativeKind == "" {
				var live bool
				// An invalid or missing claim cannot override a live Checkout
				// binding, even if archival evidence exists for the same ID.
				//nolint:tenantsql // Each Stripe Checkout ID is globally unique.
				lookupErr := r.billing.platform.Raw().QueryRowContext(ctx, `SELECT EXISTS(
					SELECT 1 FROM payment_orders WHERE provider='stripe' AND external_order_id=?)`, ev.ExternalOrderID).Scan(&live)
				if lookupErr != nil {
					return nil, lookupErr
				}
				if live {
					return nil, err
				}
				return nil, r.recordRetiredStripeCheckout(ctx, ev)
			}
			return nil, err
		}
	}
	if ev.nativeKind != "" {
		return r.nativeEvent(ctx, p, ev)
	}
	result, err := r.settleOrderWithIntent(ctx, p.Name(), ev.ExternalOrderID, ev.ExternalEventID, ev.AmountMicros, ev.Currency, "", ev.intentID)
	if errors.Is(err, ErrPaymentOrderNotFound) {
		return nil, r.recordRetiredStripeCheckout(ctx, ev)
	}
	return result, err
}

func (r *PaymentRouter) recordRetiredStripeCheckout(ctx context.Context, ev *PaymentWebhookEvent) error {
	if !validStripeID(ev.ExternalOrderID, "cs_") || !validStripeID(ev.ExternalEventID, "evt_") {
		return ErrPaymentOrderNotFound
	}
	refs := []retiredPaymentReference{{Kind: "session", ID: ev.ExternalOrderID}}
	if ev.intentID != "" {
		refs = append(refs, retiredPaymentReference{Kind: "intent", ID: ev.intentID})
	}
	return r.recordRetiredStripePaid(ctx, ev, refs)
}

func (r *PaymentRouter) recordRetiredStripePaid(ctx context.Context, ev *PaymentWebhookEvent, refs []retiredPaymentReference) error {
	matched, err := r.recordRetiredEvent(ctx, retiredPaymentEvent{
		Provider: PaymentProviderStripe, Kind: "paid", EventID: ev.ExternalEventID,
		Currency: ev.Currency, AmountMicros: ev.AmountMicros, References: refs,
	})
	if err != nil {
		return err
	}
	if !matched {
		return ErrPaymentOrderNotFound
	}
	return nil
}

func (p *StripeCheckout) create(ctx context.Context, cents int64, key, label, product string) (string, string, error) {
	form := url.Values{
		"mode": {"payment"}, "success_url": {p.returnURL}, "cancel_url": {p.returnURL},
		"client_reference_id":     {stripeCheckoutClaimPrefix + key},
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
		failure := fmt.Errorf("Stripe Checkout 响应 HTTP %d", res.StatusCode)
		retry := res.Header.Get("Stripe-Should-Retry")
		switch {
		case retry == "false", res.Header.Get("Idempotent-Replayed") == "true":
			return "", "", errors.Join(failure, errStripeCreateNoRetry)
		case retry == "true", res.StatusCode == http.StatusConflict, res.StatusCode == http.StatusTooManyRequests, res.StatusCode >= 500:
			return "", "", failure
		default:
			return "", "", errors.Join(failure, errStripeCreateNoRetry)
		}
	}
	var session struct{ ID, URL string }
	if err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&session); err != nil {
		return "", "", err
	}
	if !validStripeCheckoutURL(session.URL) || !validStripeID(session.ID, "cs_") {
		return "", "", errors.New("无效的 Stripe Checkout 会话")
	}
	return session.ID, session.URL, nil
}

func validStripeCheckoutURL(value string) bool {
	link, err := url.Parse(value)
	return err == nil && link.Scheme == "https" && link.Host == "checkout.stripe.com" && link.User == nil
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
				ClientReferenceID  string    `json:"client_reference_id"`
				PaymentIntent      stripeRef `json:"payment_intent"`
				PaymentStatus      string    `json:"payment_status"`
				AmountTotal        int64     `json:"amount_total"`
				AmountReceived     int64     `json:"amount_received"`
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
	kind := ""
	switch ev.Type {
	case "refund.created", "refund.updated", "refund.failed", "charge.refund.updated":
		kind = "refund"
	case "charge.dispute.created", "charge.dispute.updated", "charge.dispute.closed", "charge.dispute.funds_withdrawn", "charge.dispute.funds_reinstated":
		kind = "dispute"
	case "payment_intent.succeeded", "payment_intent.payment_failed", "payment_intent.canceled", "payment_intent.processing":
		if session.Metadata.Product == "auto_topup" {
			kind = "auto_intent"
		}
	case "checkout.session.completed":
		if session.Mode == "setup" && session.Metadata.Product == "auto_topup_setup" {
			kind = "setup"
		}
	case "checkout.session.expired", "checkout.session.async_payment_failed":
		if session.Mode == "payment" && (session.Metadata.Product == "wallet" || session.Metadata.Product == "subscription_term") {
			kind = "closed_checkout"
		}
	}
	if kind != "" {
		prefix := map[string]string{"refund": "re_", "dispute": "dp_", "auto_intent": "pi_", "setup": "cs_", "closed_checkout": "cs_"}[kind]
		if (!validStripeID(session.ID, prefix) && !(kind == "dispute" && validStripeID(session.ID, "du_"))) || !validStripeID(ev.ID, "evt_") {
			return nil, ErrPaymentOrderMismatch
		}
		event := &PaymentWebhookEvent{Provider: p.Name(), ExternalOrderID: session.ID, ExternalEventID: ev.ID, nativeKind: kind}
		if kind == "auto_intent" && ev.Type == "payment_intent.succeeded" && session.Currency == "usd" &&
			session.AmountReceived > 0 && session.AmountReceived <= 1_000_000 {
			event.Currency, event.AmountMicros = "USD", session.AmountReceived*10_000
		}
		if kind == "closed_checkout" && strings.HasPrefix(session.ClientReferenceID, stripeCheckoutClaimPrefix) {
			if session.Currency != "usd" || session.AmountTotal < 100 || session.AmountTotal > 1_000_000 {
				return nil, ErrPaymentOrderMismatch
			}
			event.checkoutClaim = session.ClientReferenceID
			event.checkoutProduct = session.Metadata.Product
			event.Currency = "USD"
			event.AmountMicros = session.AmountTotal * 10_000
		}
		return event, nil
	}
	if ev.Type != "checkout.session.completed" && ev.Type != "checkout.session.async_payment_succeeded" {
		return nil, nil
	}
	if (session.Metadata.Product != "wallet" && session.Metadata.Product != "subscription_term") || session.Mode != "payment" || session.PaymentStatus != "paid" {
		return nil, nil
	}
	if ev.ID == "" || session.Currency != "usd" || session.AmountTotal < 100 || session.AmountTotal > 1_000_000 || !strings.HasPrefix(session.ID, "cs_") {
		return nil, ErrPaymentOrderMismatch
	}
	if session.PaymentIntent != "" && !validStripeID(string(session.PaymentIntent), "pi_") {
		return nil, ErrPaymentOrderMismatch
	}
	event := &PaymentWebhookEvent{Provider: p.Name(), ExternalOrderID: session.ID, ExternalEventID: ev.ID, AmountMicros: session.AmountTotal * 10_000, Currency: "USD", intentID: string(session.PaymentIntent)}
	if strings.HasPrefix(session.ClientReferenceID, stripeCheckoutClaimPrefix) {
		event.checkoutClaim = session.ClientReferenceID
		event.checkoutProduct = session.Metadata.Product
	}
	return event, nil
}
