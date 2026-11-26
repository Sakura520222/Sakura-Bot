// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

func TestMySQLPublicRegistrationPolicy(t *testing.T) {
	ctx := t.Context()
	db := isolatedMySQLWikiStore(t).DB
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = "signup-" + database.NewUUIDv7Hex()
	if _, err := runner.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	pdb := database.NewPlatformDB(db)
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n")
	newReplica := func() *Server {
		return New(Deps{Config: cfg, Identity: identity.NewService(pdb, database.DialectMySQL), TenantRepo: tenantstore.NewRepository(pdb), ControlPlane: true, Logger: webTestLogger()})
	}
	a, b := newReplica(), newReplica()
	const password = "Synthetic!Pass123"
	const origin = "https://console.test"
	const addr = "2001:db8:1::42"
	const policyPath = "/api/v1/admin/registration"
	owner, err := a.identitySvc.SetupLocalAdmin(ctx, "fixture_owner", "Owner", password)
	if err != nil {
		t.Fatal(err)
	}
	session, err := a.identitySvc.IssueSessionForPrincipal(ctx, *owner, "192.0.2.1", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	admin := &http.Cookie{Name: cookieNameHTTPS, Value: session.AccessToken}

	request := func(s *Server, method, path, ip string, cookie *http.Cookie, body any, want int) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, origin+path, bytes.NewReader(raw))
		r.RemoteAddr = net.JoinHostPort(ip, "1234")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		var env struct {
			Code string
			Data map[string]any
		}
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if w.Code != want {
			t.Fatalf("%s %s: got %d/%s, want %d", method, path, w.Code, env.Code, want)
		}
		return w, env.Data
	}
	register := func(s *Server, ip, name, invite string, want int) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		return request(s, "POST", "/api/v1/auth/register", ip, nil, map[string]string{"username": name, "password": password, "invite_code": invite, "locale": "en-US"}, want)
	}
	setMode := func(s *Server, c *http.Cookie, enabled bool, rev, want int) {
		t.Helper()
		request(s, "PUT", policyPath, addr, c, map[string]any{"public_enabled": enabled, "revision": rev}, want)
	}
	public := func(s *Server, want bool) {
		t.Helper()
		_, data := request(s, "GET", "/api/v1/auth/session", addr, nil, nil, 200)
		if data["public_registration"] != want {
			t.Fatalf("public_registration=%v, want %v", data["public_registration"], want)
		}
	}
	tgLogin := func(s *Server, ip string, id int64, intent wiki.ConsoleLoginIntent, cookie *http.Cookie, want string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", origin+"/api/wiki/account/callback", nil)
		r.RemoteAddr = net.JoinHostPort(ip, "1234")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		reason := ""
		s.finishConsoleOIDC(w, r, wiki.LoginConfig{Origin: origin}, intent, wiki.TelegramIdentity{TelegramID: id, Subject: []byte(fmt.Sprint("verified-", id)), DisplayName: "Telegram fixture"}, func(v string) { reason = v })
		if reason != want || (want != "" && len(w.Result().Cookies()) != 0) || (want == "" && w.Code != 303) {
			t.Fatalf("OIDC %d: %s/%d want %q", id, reason, w.Code, want)
		}
		return w
	}

	public(a, false)
	register(b, addr, "closed_user", "", 403)
	tgLogin(b, addr, 9001, wiki.ConsoleLoginIntent{}, nil, "invite")
	_, p := request(a, "GET", policyPath, addr, admin, nil, 200)
	if p["revision"] != float64(1) || p["public_enabled"] != false {
		t.Fatalf("initial policy: %v", p)
	}
	setMode(a, admin, true, 1, 200)
	public(b, true)
	setMode(b, admin, false, 1, 409)
	register(a, addr, "bad_invite", "DOES-NOT-EXIST", 403)
	tgLogin(b, addr, 9001, wiki.ConsoleLoginIntent{InviteCode: "DOES-NOT-EXIST"}, nil, "invite")
	w, created := register(a, addr, "local_owner", "", 201)
	token := w.Result().Cookies()[0]
	_, local := request(b, "GET", "/api/v1/auth/session", addr, token, nil, 200)
	tid, _ := created["tenant_id"].(string)
	if tid == "" || tid == tenant.DefaultTenantID || local["tenant_id"] != tid || local["community_id"] == nil || local["community_id"] == "" || local["is_platform_owner"] != false {
		t.Fatalf("local tenant scope: %v", local)
	}
	setMode(b, token, false, 2, 403)
	var name, role string
	var n int
	if err := db.QueryRowContext(ctx, `SELECT c.name,m.role FROM communities c JOIN tenant_members m ON c.tenant_id=m.tenant_id WHERE c.tenant_id=? AND m.user_id=?`, tid, created["user_id"]).Scan(&name, &role); err != nil || name != "local_owner" || role != tenant.RoleTenantOwner {
		t.Fatalf("personal community: %s,%s: %v", name, role, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM billing_accounts WHERE tenant_id=? AND available_balance_micros=0 AND ai_enabled=FALSE`, tid).Scan(&n); err != nil || n != 1 {
		t.Fatalf("new wallet: %d, %v", n, err)
	}
	sub, err := billing.NewService(pdb, database.DialectMySQL).GetSubscription(tenant.WithContext(ctx, tenant.Context{TenantID: tid}))
	if err != nil || sub.PlanCode != "free" {
		t.Fatalf("free plan: %v, %v", sub, err)
	}
	register(b, addr, "local_owner", "", 409) // All writes, including a reserved quota slot, roll back.
	tg := tgLogin(b, addr, 9001, wiki.ConsoleLoginIntent{}, nil, "")
	_, oidc := request(a, "GET", "/api/v1/auth/session", addr, tg.Result().Cookies()[0], nil, 200)
	if oidc["tenant_id"] == tid || oidc["tenant_id"] == tenant.DefaultTenantID || oidc["community_id"] == local["community_id"] || oidc["is_platform_owner"] != false {
		t.Fatalf("Telegram tenant: %v", oidc)
	}
	lastSlot := make(chan error, 2)
	for i, replica := range []*Server{a, b} {
		go func() {
			_, err := replica.identitySvc.RegisterLocal(ctx, "", fmt.Sprint("last_slot_", i), "", password, "", "", addr, "", true)
			lastSlot <- err
		}()
	}
	x, y := <-lastSlot, <-lastSlot
	if !(x == nil && errors.Is(y, identity.ErrSignupLimited) || y == nil && errors.Is(x, identity.ErrSignupLimited)) {
		t.Fatalf("racing on last network slot: %v, %v", x, y)
	}
	limited, _ := register(b, "2001:db8:1::dead", "quota_exhausted", "", 429)
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
	tgLogin(a, addr, 9002, wiki.ConsoleLoginIntent{}, nil, "limited")
	tgLogin(b, addr, 9001, wiki.ConsoleLoginIntent{}, nil, "")
	if _, err := a.identitySvc.CreateInviteCode(ctx, owner.UserID, "ONE-TIME", 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	for i, s := range []*Server{a, b} {
		go func() {
			_, e := s.identitySvc.RegisterWithInvite(ctx, "ONE-TIME", fmt.Sprint("invite_", i), "", password, "", "", "", "")
			errs <- e
		}()
	}
	first, second := <-errs, <-errs
	if !(first == nil && errors.Is(second, identity.ErrInvalidInviteCode) || second == nil && errors.Is(first, identity.ErrInvalidInviteCode)) {
		t.Fatalf("one-time admission: %v, %v", first, second)
	}
	// Simulate the site's last hourly slot independently of the IPv6 network.
	res, err := db.ExecContext(ctx, `UPDATE platform_registration_counts SET used=100 WHERE subject_key='total' AND used=3`)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := res.RowsAffected(); err != nil || rows != 1 {
		t.Fatalf("seed site limit: %d, %v", rows, err)
	}
	register(b, "192.0.2.44", "site_limit", "", 429)
	if _, err := db.ExecContext(ctx, `UPDATE platform_registration_counts SET used=3 WHERE subject_key='total'`); err != nil {
		t.Fatal(err)
	}
	setMode(b, admin, false, 2, 200)
	public(a, false)
	register(a, "198.51.100.2", "closed_again", "", 403)
	tgLogin(a, addr, 9002, wiki.ConsoleLoginIntent{}, nil, "invite")
	tgLogin(a, addr, 9001, wiki.ConsoleLoginIntent{}, nil, "")
	localSession, err := a.identitySvc.VerifyAccessSession(ctx, token.Value)
	if err != nil {
		t.Fatal(err)
	}
	link := wiki.ConsoleLoginIntent{LinkSessionID: localSession.SessionID}
	tgLogin(b, addr, 9003, link, tg.Result().Cookies()[0], "expired")
	tgLogin(b, addr, 9003, link, token, "")
	linked := tgLogin(a, addr, 9003, wiki.ConsoleLoginIntent{}, nil, "")
	_, linkedSession := request(a, "GET", "/api/v1/auth/session", addr, linked.Result().Cookies()[0], nil, 200)
	if linkedSession["user_id"] != created["user_id"] || linkedSession["tenant_id"] != tid {
		t.Fatalf("link created another account: %v", linkedSession)
	}
	if err := db.QueryRowContext(ctx, `SELECT used FROM platform_registration_counts WHERE subject_key='total'`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("public admissions: %d, %v", n, err)
	}
	setMode(a, admin, true, 3, 200)
	type loginResult struct {
		tokens *identity.SessionTokens
		err    error
	}
	replayed := make(chan loginResult, 2)
	for _, replica := range []*Server{a, b} {
		go func() {
			tokens, err := replica.identitySvc.TelegramConsoleSession(ctx, identity.TelegramOIDCProfile{TelegramID: 9004, Subject: "fixture-same-subject"}, "", "192.0.2.13", "fixture", true)
			replayed <- loginResult{tokens, err}
		}()
	}
	one, two := <-replayed, <-replayed
	if one.err != nil || two.err != nil {
		t.Fatalf("concurrent verified login: %v, %v", one.err, two.err)
	}
	if one.tokens.Principal.UserID != two.tokens.Principal.UserID || one.tokens.Principal.TenantID != two.tokens.Principal.TenantID || one.tokens.SessionID == two.tokens.SessionID {
		t.Fatal("concurrent login must use one account and independent sessions")
	}
	if err := db.QueryRowContext(ctx, `SELECT used FROM platform_registration_counts WHERE subject_key='total'`).Scan(&n); err != nil || n != 4 {
		t.Fatalf("concurrent first login charged %d, %v", n, err)
	}
}
