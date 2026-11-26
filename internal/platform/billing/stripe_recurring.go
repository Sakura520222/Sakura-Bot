package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

type stripeRef string

func (s *stripeRef) UnmarshalJSON(data []byte) error {
	var id string
	if err := json.Unmarshal(data, &id); err != nil {
		var obj struct{ ID string }
		if err = json.Unmarshal(data, &obj); err != nil {
			return err
		}
		id = obj.ID
	}
	*s = stripeRef(id)
	return nil
}

var stripeID = regexp.MustCompile(`^[a-zA-Z0-9_]{4,127}$`)

func validStripeID(id, prefix string) bool {
	return strings.HasPrefix(id, prefix) && stripeID.MatchString(id)
}

type stripeHTTPError int

func (e stripeHTTPError) Error() string { return fmt.Sprintf("Stripe HTTP %d", e) }
func (p *StripeCheckout) api(ctx context.Context, method, path, key string, form url.Values, out any) error {
	var body io.Reader
	if method == http.MethodGet {
		if len(form) > 0 {
			path += "?" + form.Encode()
		}
	} else {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.stripe.com/v1/"+path, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth(p.secret, "")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	response, err := p.httpClient.Do(req)
	if err != nil {
		return errors.New("Stripe gateway unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return stripeHTTPError(response.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(out)
}

type setupSession struct {
	ID, URL, Mode, Status string
	Customer              stripeRef
	Setup                 struct {
		ID, Status, Usage string
		Customer          stripeRef
		Method            stripeRef `json:"payment_method"`
		Metadata          map[string]string
	} `json:"setup_intent"`
	Metadata map[string]string
}

func (p *StripeCheckout) setup(ctx context.Context, id string, amount, threshold, cap int64) (string, string, string, error) {
	var customer struct{ ID string }
	if err := p.api(ctx, "POST", "customers", "sakura-customer-"+id, url.Values{"metadata[sakura_consent]": {id}}, &customer); err != nil {
		return "", "", "", err
	}
	if !validStripeID(customer.ID, "cus_") {
		return "", "", "", ErrPaymentOrderMismatch
	}
	var session struct{ ID, URL string }
	form := url.Values{"mode": {"setup"}, "customer": {customer.ID}, "payment_method_types[]": {"card"}, "success_url": {p.returnURL}, "cancel_url": {p.returnURL},
		"metadata[sakura_product]": {"auto_topup_setup"}, "metadata[sakura_consent]": {id}, "setup_intent_data[metadata][sakura_consent]": {id},
		"custom_text[submit][message]": {fmt.Sprintf("Authorize Sakura-Bot to charge USD %.2f when your wallet falls below USD %.2f, at most once per UTC day and up to USD %.2f per UTC month. Disable this authorization in Billing.", float64(amount)/100, float64(threshold)/100, float64(cap)/100)}}
	if err := p.api(ctx, "POST", "checkout/sessions", "sakura-setup-"+id, form, &session); err != nil {
		return "", "", "", err
	}
	u, err := url.Parse(session.URL)
	if err != nil || u.Scheme != "https" || u.Host != "checkout.stripe.com" || u.User != nil || !validStripeID(session.ID, "cs_") {
		return "", "", "", ErrPaymentOrderMismatch
	}
	return customer.ID, session.ID, session.URL, nil
}

type stripeIntent struct {
	LastError struct {
		Code    string `json:"code"`
		Decline string `json:"decline_code"`
	} `json:"last_payment_error"`
	ID, Status, Currency string
	Amount               int64
	Received             int64 `json:"amount_received"`
	Customer             stripeRef
	Method               stripeRef `json:"payment_method"`
	Charge               stripeRef `json:"latest_charge"`
	Metadata             map[string]string
}

func (p *StripeCheckout) createIntent(ctx context.Context, order, customer, method string, cents int64) (stripeIntent, error) {
	var pi stripeIntent
	form := url.Values{"amount": {strconv.FormatInt(cents, 10)}, "currency": {"usd"}, "customer": {customer}, "payment_method": {method}, "payment_method_types[]": {"card"},
		"metadata[sakura_product]": {"auto_topup"}, "metadata[sakura_order]": {order}}
	err := p.api(ctx, "POST", "payment_intents", "sakura-new-"+order, form, &pi)
	return pi, err
}
func (p *StripeCheckout) confirmIntent(ctx context.Context, pi, order string) (stripeIntent, error) {
	var out stripeIntent
	if !validStripeID(pi, "pi_") {
		return out, ErrPaymentOrderMismatch
	}
	err := p.api(ctx, "POST", "payment_intents/"+pi+"/confirm", "sakura-confirm-"+order, url.Values{"off_session": {"true"}}, &out)
	return out, err
}
func (p *StripeCheckout) getIntent(ctx context.Context, id string) (stripeIntent, error) {
	var pi stripeIntent
	if !validStripeID(id, "pi_") {
		return pi, ErrPaymentOrderMismatch
	}
	err := p.api(ctx, "GET", "payment_intents/"+id, "", nil, &pi)
	return pi, err
}
