// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type retirementHTTPCall struct {
	method, path, body string
	status             int
}

func retirementCheckoutTransport(t *testing.T, calls []retirementHTTPCall) http.RoundTripper {
	t.Helper()
	next := 0
	t.Cleanup(func() {
		if next != len(calls) {
			t.Errorf("got %d of %d expected provider calls", next, len(calls))
		}
	})
	return stripeTransport(func(req *http.Request) (*http.Response, error) {
		if next >= len(calls) {
			t.Errorf("unexpected provider request: %s %s", req.Method, req.URL.Path)
			return nil, errors.New("unexpected provider request")
		}
		call := calls[next]
		next++
		if req.Method != call.method || req.URL.Path != call.path {
			t.Errorf("got %s %s, want %s %s", req.Method, req.URL.Path, call.method, call.path)
		}
		if req.Method == http.MethodPatch {
			if body, err := io.ReadAll(req.Body); err != nil || string(body) != `{"status":"canceled"}` {
				t.Errorf("unexpected Paddle cancellation body: %s, %v", body, err)
			}
		}
		return &http.Response{StatusCode: call.status, Body: io.NopCloser(strings.NewReader(call.body)), Header: make(http.Header)}, nil
	})
}

func TestStripeRetirementCheckout(t *testing.T) {
	const id, intent = "cs_test_retirement", "pi_retirement"
	const path = "/v1/checkout/sessions/" + id
	session := func(state, payment, pi string, amount int) string {
		return fmt.Sprintf(`{"id":%q,"mode":"payment","status":%q,"payment_status":%q,"payment_intent":%q,"currency":"usd","amount_total":%d}`, id, state, payment, pi, amount)
	}
	for _, tc := range []struct {
		name string
		http []retirementHTTPCall
		want retirementCheckoutResult
		err  error
	}{
		{"expire open checkout", []retirementHTTPCall{
			{"GET", path, session("open", "unpaid", "", 100), 200},
			{"POST", path + "/expire", session("expired", "unpaid", "", 100), 200},
		}, retirementCheckoutResult{closedUnpaid: true}, nil},
		{"payment wins expiry race", []retirementHTTPCall{
			{"GET", path, session("open", "unpaid", intent, 100), 200},
			{"POST", path + "/expire", "", 400},
			{"GET", path, session("complete", "paid", intent, 100), 200},
		}, retirementCheckoutResult{paid: true, intentID: intent}, nil},
		{"complete can still be unpaid", []retirementHTTPCall{
			{"GET", path, session("complete", "unpaid", intent, 100), 200},
		}, retirementCheckoutResult{}, nil},
		{"expired with canceled intent", []retirementHTTPCall{
			{"GET", path, session("expired", "unpaid", intent, 100), 200},
			{"GET", "/v1/payment_intents/" + intent, `{"id":"pi_retirement","status":"canceled","amount":100,"amount_received":0,"currency":"usd"}`, 200},
		}, retirementCheckoutResult{closedUnpaid: true}, nil},
		{"expired with processing intent", []retirementHTTPCall{
			{"GET", path, session("expired", "unpaid", intent, 100), 200},
			{"GET", "/v1/payment_intents/" + intent, `{"id":"pi_retirement","status":"processing","amount":100,"amount_received":0,"currency":"usd"}`, 200},
		}, retirementCheckoutResult{}, nil},
		{"authorization failure", []retirementHTTPCall{
			{"GET", path, "", 403},
		}, retirementCheckoutResult{}, stripeHTTPError(403)},
		{"amount mismatch", []retirementHTTPCall{
			{"GET", path, session("open", "unpaid", "", 101), 200},
		}, retirementCheckoutResult{}, ErrPaymentOrderMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &StripeCheckout{httpClient: &http.Client{Transport: retirementCheckoutTransport(t, tc.http)}}
			got, err := p.retirementCheckout(t.Context(), id, 1_000_000, "USD")
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("got %+v, %v; want %+v, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

func TestPaddleRetirementCheckout(t *testing.T) {
	const id = "txn_00000000000000000000000001"
	const path = "/transactions/" + id
	transaction := func(state, balance, payments string) string {
		return fmt.Sprintf(`{"data":{"id":%q,"status":%q,"currency_code":"USD","collection_mode":"automatic","details":{"totals":{"grand_total":"100","balance":%q}},"payments":%s}}`, id, state, balance, payments)
	}
	for _, tc := range []struct {
		name string
		http []retirementHTTPCall
		want retirementCheckoutResult
		err  bool
	}{
		{"cancel checkout with no payment attempts", []retirementHTTPCall{
			{"GET", path, transaction("ready", "100", `[]`), 200},
			{"PATCH", path, transaction("canceled", "100", `[]`), 200},
		}, retirementCheckoutResult{closedUnpaid: true}, false},
		{"authorized payment is still live", []retirementHTTPCall{
			{"GET", path, transaction("ready", "100", `[{"status":"authorized"}]`), 200},
		}, retirementCheckoutResult{}, false},
		{"completed transaction is paid", []retirementHTTPCall{
			{"GET", path, transaction("completed", "0", `[{"status":"captured"}]`), 200},
		}, retirementCheckoutResult{paid: true}, false},
		{"paid transaction can still be processing", []retirementHTTPCall{
			{"GET", path, transaction("paid", "0", `[{"status":"captured"}]`), 200},
		}, retirementCheckoutResult{}, false},
		{"canceled without payment history needs review", []retirementHTTPCall{
			{"GET", path, transaction("canceled", "100", `null`), 200},
		}, retirementCheckoutResult{}, false},
		{"cancellation race needs another read", []retirementHTTPCall{
			{"GET", path, transaction("ready", "100", `[]`), 200},
			{"PATCH", path, "", 400},
		}, retirementCheckoutResult{}, true},
		{"not found does not prove cancellation", []retirementHTTPCall{
			{"GET", path, "", 404},
		}, retirementCheckoutResult{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &PaddleCheckout{apiOrigin: "https://sandbox-api.paddle.com", client: &http.Client{Transport: retirementCheckoutTransport(t, tc.http)}}
			got, err := p.retirementCheckout(t.Context(), id, 1_000_000, "USD")
			if got != tc.want || (err != nil) != tc.err {
				t.Fatalf("got %+v, %v; want %+v, error=%v", got, err, tc.want, tc.err)
			}
		})
	}
}
