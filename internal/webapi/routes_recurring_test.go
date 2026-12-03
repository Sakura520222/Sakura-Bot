package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPaymentRetirementReviewRequiresOwnerConfirmation(t *testing.T) {
	server := &Server{billingSvc: &billing.Service{}, paymentRouter: &billing.PaymentRouter{}}
	mux := http.NewServeMux()
	server.registerRecurringRoutes(mux)
	for _, tc := range []struct {
		name, role, body, code string
		platformOwner          bool
		status                 int
	}{
		{"tenant owner", tenant.RoleTenantOwner, `{"action":"retirement_reconciled","confirm":true,"evidence":"fixture"}`, "FORBIDDEN", false, 403},
		{"owner role without verified flag", tenant.RolePlatformOwner, `{"action":"retirement_reconciled","confirm":true,"evidence":"fixture"}`, "PLATFORM_ADMIN_REQUIRED", false, 403},
		{"missing confirmation", tenant.RolePlatformOwner, `{"action":"retirement_reconciled","evidence":"fixture"}`, "CONFIRMATION_REQUIRED", true, 400},
		{"blank evidence", tenant.RolePlatformOwner, `{"action":"retirement_reconciled","confirm":true,"evidence":"  "}`, "CONFIRMATION_REQUIRED", true, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/v1/admin/billing/payment-reviews/retire-fixture", strings.NewReader(tc.body))
			ctx := tenant.WithContext(r.Context(), tenant.Context{TenantID: tenant.DefaultTenantID, Roles: []string{tc.role}})
			ctx = ContextWithUser(ctx, WebUIUser{UserID: "fixture", IsPlatformOwner: tc.platformOwner})
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r.WithContext(ctx))
			if w.Code != tc.status || !strings.Contains(w.Body.String(), `"code":"`+tc.code+`"`) {
				t.Fatalf("status=%d body=%s, want %d %s", w.Code, w.Body.String(), tc.status, tc.code)
			}
		})
	}
}

func TestTenantBillingNoticesAndExport(t *testing.T) {
	var db *sql.DB
	s, _ := openP2BillingServer(t, netpolicy.DeployModeSaaS, func(raw *sql.DB) { db = raw })
	owner := func(role string) (*http.Cookie, context.Context) {
		tid, uid := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
		if _, err := db.Exec(`INSERT INTO tenants(id,slug,name,status,default_locale,timezone,created_at,updated_at) VALUES(?,?,?,'active','en-US','UTC','2026-01-01','2026-01-01')`, tid, tid, tid); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO platform_users(id,username,display_name,status,locale,timezone,is_platform_owner,mfa_enabled,created_at,updated_at) VALUES(?,?,?,'active','en-US','UTC',FALSE,FALSE,'2026-01-01','2026-01-01')`, uid, uid, uid); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status,created_at,updated_at) VALUES(?,?,?,'active','2026-01-01','2026-01-01')`, tid, uid, role); err != nil {
			t.Fatal(err)
		}
		session, err := s.identitySvc.IssueSessionForPrincipal(t.Context(), identity.Principal{UserID: uid, TenantID: tid, Username: uid, Roles: []string{role}}, "", "")
		if err != nil {
			t.Fatal(err)
		}
		return &http.Cookie{Name: cookieNameHTTPS, Value: session.AccessToken}, tenant.WithContext(t.Context(), tenant.Context{TenantID: tid, ActorID: uid})
	}
	a, ctx := owner(tenant.RoleTenantOwner)
	b, _ := owner(tenant.RoleAnalyst)
	req := func(c *http.Cookie, verb, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(verb, "https://tenant.example"+path, strings.NewReader(body))
		r.AddCookie(c)
		r.Header.Set("Origin", "https://tenant.example")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: expected %d, got %d %s", path, want, w.Code, w.Body.String())
		}
		return w
	}
	req(a, "PUT", "/api/v1/billing/settings", `{"auto_topup_enabled":true}`, 409)
	req(b, "DELETE", "/api/v1/billing/automatic-authorization", "", 403)
	req(b, "GET", "/api/v1/admin/billing/payment-reviews", "", 403)
	if _, _, err := s.billingSvc.CreditTopUp(ctx, 10_000, billing.LedgerTypeTopUp, "seed", "", "=1+2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.billingSvc.SettleUsage(ctx, billing.SettleRequest{IdempotencyKey: "small", Price: billing.ModelPrice{InputMicrosPer1M: 1000000}, Usage: llm.Usage{PromptTokens: 10}}); err != nil {
		t.Fatal(err)
	}
	var summary struct{ Data billing.RecurringSummary }
	if err := json.Unmarshal(req(a, "GET", "/api/v1/billing/payments", "", 200).Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Data.Unread != 1 || len(summary.Data.Notices) != 1 || summary.Data.Notices[0].Kind != "low_balance" {
		t.Fatal(summary)
	}
	if w := req(b, "GET", "/api/v1/billing/payments", "", 200); strings.Contains(w.Body.String(), "low_balance") {
		t.Fatal(w.Body.String())
	}
	req(a, "POST", "/api/v1/billing/notices/read", `{"ids":["`+summary.Data.Notices[0].ID+`"]}`, 200)
	if w := req(a, "GET", "/api/v1/billing/notices/unread", "", 200); !strings.Contains(w.Body.String(), `"unread":0`) {
		t.Fatal(w.Body.String())
	}
	now := time.Now().UTC().Format(time.DateOnly)
	path := "/api/v1/billing/export?kind=ledger&from=" + now + "&to=" + now
	if w := req(a, "GET", path, "", 200); !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") || !strings.Contains(w.Body.String(), "'=1+2") {
		t.Fatal(w.Body.String())
	}
	if w := req(b, "GET", path, "", 200); strings.Contains(w.Body.String(), "=1+2") {
		t.Fatal("foreign ledger exported")
	}
	req(a, "GET", "/api/v1/billing/export?kind=usage&from=2000-01-01&to=2030-01-01", "", 400)
}
