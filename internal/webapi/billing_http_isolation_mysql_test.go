// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLTenantBillingHTTPIsolation(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	encode := func(body any) string {
		t.Helper()
		data, err := json.Marshal(body)
		check(err)
		return string(data)
	}
	migrations, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	check(err)
	migrations.LockName = "billing-http-" + database.NewUUIDv7Hex()
	_, err = migrations.Apply(ctx, raw)
	check(err)
	manager := &db.Manager{DB: raw}
	platform := manager.PlatformDB()
	ident := identity.NewService(platform, database.DialectMySQL)
	ledger := billing.NewService(platform, database.DialectMySQL)
	payments := billing.NewPaymentRouter(ledger)
	server := New(Deps{
		Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), DB: manager, ControlPlane: true,
		Identity: ident, Billing: ledger, Payments: payments, Logger: webTestLogger(),
	})
	const origin = "https://console.test"
	const billingPath = "/api/v1/billing"
	type session struct {
		cookie    *http.Cookie
		tid, csrf string
		order     string
		note      string
		amount    int64
	}
	request := func(user session, method, path, expectTenant, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		if user.cookie != nil {
			r.AddCookie(user.cookie)
			r.Header.Set("X-CSRF-Token", user.csrf)
		}
		if expectTenant != "" {
			r.Header.Set("X-Tenant-ID", expectTenant)
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: HTTP %d; want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w
	}
	seed := func(label string, amount int64) session {
		t.Helper()
		username, invite := "bill_"+label, "BILLING-"+label
		const password = "SyntheticBillingFixture!2026"
		_, err := ident.CreateInviteCode(ctx, "", invite, 1, time.Hour)
		check(err)
		registered, err := ident.RegisterWithInvite(ctx, invite, username, username, password, "Billing "+label, "en-US", "", "")
		check(err)
		login := request(session{}, http.MethodPost, "/api/v1/auth/login", "", encode(map[string]string{"username": username, "password": password}), http.StatusOK)
		var auth struct {
			Data struct {
				TenantID      string   `json:"tenant_id"`
				CSRFToken     string   `json:"csrf_token"`
				Roles         []string `json:"roles"`
				PlatformOwner bool     `json:"is_platform_owner"`
			}
		}
		check(json.Unmarshal(login.Body.Bytes(), &auth))
		user := session{tid: auth.Data.TenantID, csrf: auth.Data.CSRFToken, note: "=" + label + "-private-ledger", amount: amount}
		for _, cookie := range login.Result().Cookies() {
			if cookie.Name == cookieNameHTTPS && cookie.Secure && cookie.HttpOnly && cookie.Value != "" {
				user.cookie = cookie
				break
			}
		}
		if user.cookie == nil || user.tid == "" || user.tid != registered.Principal.TenantID || user.csrf == "" ||
			auth.Data.PlatformOwner || !slices.Contains(auth.Data.Roles, tenant.RoleTenantOwner) {
			t.Fatalf("fixture did not log in as a tenant owner: %s", label)
		}
		// The internal operator receipt writes a paid order, a ledger entry and a
		// notice. This router has no external payment providers registered.
		result, err := payments.ApplyPaidEvent(ctx, billing.PaymentWebhookEvent{
			TenantID: user.tid, Provider: billing.PaymentProviderRedeemCode, ExternalOrderID: "fixture-" + label,
			AmountMicros: amount, CreditsMicros: amount, Currency: "USD", Note: user.note,
		})
		check(err)
		user.order = result.OrderID
		return user
	}
	a, b := seed("alpha", 5_000_000), seed("beta", 7_000_000)
	if a.tid == b.tid || a.order == "" || a.order == b.order {
		t.Fatal("fixture identities or orders are not distinct")
	}

	readLedger := func(user session, header string) billing.LedgerEntry {
		t.Helper()
		var out struct {
			Data struct{ Items []billing.LedgerEntry }
		}
		w := request(user, http.MethodGet, billingPath+"/ledger", header, "", http.StatusOK)
		check(json.Unmarshal(w.Body.Bytes(), &out))
		if len(out.Data.Items) != 1 {
			t.Fatalf("unexpected ledger row count: %d", len(out.Data.Items))
		}
		item := out.Data.Items[0]
		if item.PublicID == "" || item.TenantID != user.tid || item.ReferenceID != user.order || item.AmountMicros != user.amount || item.Note != user.note {
			t.Fatalf("ledger reply escaped authenticated scope: %v", item)
		}
		return item
	}
	readPayments := func(user session, header string, unread int) billing.Notice {
		t.Helper()
		var out struct{ Data billing.RecurringSummary }
		w := request(user, http.MethodGet, billingPath+"/payments", header, "", http.StatusOK)
		check(json.Unmarshal(w.Body.Bytes(), &out))
		orders, notices := out.Data.Orders, out.Data.Notices
		if len(orders) != 1 || orders[0].ID != user.order || orders[0].State != "paid" || orders[0].Amount != user.amount ||
			len(notices) != 1 || notices[0].ID == "" || notices[0].Kind != "payment_received" || notices[0].Ref != user.order ||
			out.Data.Unread != unread || notices[0].Read != (unread == 0) {
			t.Fatalf("payment reply escaped authenticated scope: orders=%v notices=%v unread=%d", orders, notices, out.Data.Unread)
		}
		return notices[0]
	}
	readAccount := func(user session, enabled bool) {
		t.Helper()
		var out struct {
			Data struct{ Account billing.Account }
		}
		w := request(user, http.MethodGet, billingPath+"/overview", user.tid, "", http.StatusOK)
		check(json.Unmarshal(w.Body.Bytes(), &out))
		account := out.Data.Account
		if account.TenantID != user.tid || account.AvailableBalanceMicros != user.amount || account.AIEnabled != enabled {
			t.Fatalf("incorrect account state: %+v", account)
		}
	}
	aLedger, bLedger := readLedger(a, a.tid), readLedger(b, b.tid)
	aNotice, bNotice := readPayments(a, a.tid, 1), readPayments(b, b.tid, 1)
	// Reads stay session scoped when the browser supplies a different tenant header.
	readLedger(b, a.tid)
	readPayments(b, a.tid, 1)
	readAccount(a, false)
	readAccount(b, false)
	date := time.Now().UTC()
	for _, fixture := range []struct {
		user   session
		ledger billing.LedgerEntry
	}{{a, aLedger}, {b, bLedger}} {
		for _, exp := range []struct {
			kind, id  string
			amountCol int
		}{{"ledger", fixture.ledger.PublicID, 3}, {"payments", fixture.user.order, 4}} {
			path := billingPath + "/export?kind=" + exp.kind + "&from=" + date.AddDate(0, 0, -1).Format(time.DateOnly) + "&to=" + date.Format(time.DateOnly)
			w := request(fixture.user, http.MethodGet, path, fixture.user.tid, "", http.StatusOK)
			rows, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
			check(err)
			if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") || len(rows) != 2 || len(rows[1]) <= exp.amountCol ||
				rows[1][0] != exp.id || rows[1][exp.amountCol] != strconv.FormatInt(fixture.user.amount, 10) {
				t.Fatalf("incorrect %s export: %v", exp.kind, rows)
			}
			if exp.kind == "ledger" && rows[1][len(rows[1])-1] != "'"+fixture.user.note {
				t.Fatal("ledger CSV note was not scoped and escaped")
			}
		}
	}
	settings := billingPath + "/settings"
	w := request(b, http.MethodPut, settings, a.tid, `{"ai_enabled":true}`, http.StatusConflict)
	if !strings.Contains(w.Body.String(), `"code":"TENANT_CHANGED"`) {
		t.Fatalf("wrong tenant header was not explicitly rejected: %s", w.Body)
	}
	request(b, http.MethodPost, "/api/v1/admin/billing/payment-reviews/retire-order-"+a.order, b.tid,
		`{"action":"retirement_reconciled","confirm":true,"evidence":"fixture"}`, http.StatusForbidden)
	readNotice := func(user session, notice string) {
		t.Helper()
		request(user, http.MethodPost, billingPath+"/notices/read", user.tid,
			encode(map[string][]string{"ids": {notice}}), http.StatusOK)
	}
	readNotice(b, aNotice.ID)
	readPayments(a, a.tid, 1)
	readPayments(b, b.tid, 1)
	readAccount(b, false)
	readNotice(b, bNotice.ID)
	request(b, http.MethodPut, settings, b.tid, `{"ai_enabled":true}`, http.StatusOK)
	readAccount(b, true)
	readPayments(b, b.tid, 0)
	readAccount(a, false)
	readPayments(a, a.tid, 1)
	if item := readLedger(a, a.tid); item != aLedger {
		t.Fatal("B's write attempts changed A's ledger")
	}
}
