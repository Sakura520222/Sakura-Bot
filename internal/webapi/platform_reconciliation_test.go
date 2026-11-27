package webapi

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestPlatformReconciliationOwnerOnly(t *testing.T) {
	var raw *sql.DB
	s, _ := openP2BillingServer(t, netpolicy.DeployModeSaaS, func(db *sql.DB) { raw = db })
	if _, err := raw.Exec(`CREATE TABLE erased_financial_records(category TEXT,provider TEXT,currency TEXT,event_type TEXT,
		event_time TEXT,amount_micros INTEGER,balance_micros INTEGER,purge_after INTEGER)`); err != nil {
		t.Fatal(err)
	}
	cookieFor := func(principal identity.Principal) *http.Cookie {
		t.Helper()
		session, err := s.identitySvc.IssueSessionForPrincipal(t.Context(), principal, "", "")
		if err != nil {
			t.Fatal(err)
		}
		return &http.Cookie{Name: cookieNameHTTPS, Value: session.AccessToken}
	}
	const route = "/api/v1/admin/billing/reconciliation"
	const dates = "?from=2026-03-08&to=2026-03-08"
	req := func(cookie *http.Cookie, suffix string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "https://tenant.example"+route+suffix, nil)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("expected %d for %q, got %d: %s", status, suffix, w.Code, w.Body)
		}
		return w
	}
	req(nil, dates, http.StatusUnauthorized)
	tid, uid := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
	if _, err := raw.Exec(`INSERT INTO tenants(id,slug,name,status,default_locale,timezone,created_at,updated_at)
		VALUES(?,?,?,'active','en-US','UTC','2026-01-01','2026-01-01')`, tid, tid, tid); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO platform_users(id,username,display_name,created_at,updated_at)
		VALUES(?,?,?,'2026-01-01','2026-01-01')`, uid, uid, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status,created_at,updated_at)
		VALUES(?,?,'tenant_owner','active','2026-01-01','2026-01-01')`, tid, uid); err != nil {
		t.Fatal(err)
	}
	ordinary := cookieFor(identity.Principal{UserID: uid, TenantID: tid, Username: uid, Roles: []string{tenant.RoleTenantOwner}})
	req(ordinary, dates, http.StatusForbidden)
	req(ordinary, dates+"&format=csv", http.StatusForbidden)
	admin, err := s.identitySvc.SetupLocalAdmin(t.Context(), "recon_admin", "Report admin", "SyntheticPass2026!")
	if err != nil {
		t.Fatal(err)
	}
	platform := cookieFor(*admin)
	req(platform, "?from=2020-01-01&to=2026-03-08", http.StatusBadRequest)
	if w := req(platform, dates, http.StatusOK); !strings.Contains(w.Body.String(), `"balance_micros":"0"`) ||
		w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Body.String())
	}
	w := req(platform, dates+"&format=csv", http.StatusOK)
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "sakura-reconciliation-2026-03-08-2026-03-08.csv") ||
		!strings.Contains(w.Body.String(), "wallets,live,,USD,available_balance,0,0,") ||
		w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Body.String())
	}
}
