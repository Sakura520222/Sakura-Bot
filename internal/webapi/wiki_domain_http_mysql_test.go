// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/lifecycle"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLWikiDomainHTTP(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	runner, e := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(e)
	runner.LockName = "domain-" + database.NewUUIDv7Hex()
	_, e = runner.Apply(ctx, raw)
	must(e)
	manager := &db.Manager{DB: raw}
	pdb := manager.PlatformDB()
	bill := billing.NewService(pdb, database.DialectMySQL)
	ident := identity.NewService(pdb, database.DialectMySQL)
	user, e := ident.SetupLocalAdmin(ctx, "host_owner", "Host owner", "SyntheticPass2026!")
	must(e)
	local, e := ident.IssueSessionForPrincipal(ctx, *user, "192.0.2.1", "fixture")
	must(e)
	owner := tenant.WithContext(ctx, tenant.Context{TenantID: tenant.DefaultTenantID, CommunityID: tenant.DefaultCommunityID, ActorID: user.UserID, Roles: user.Roles})
	_, e = bill.UpsertSubscription(owner, "pro", time.Now(), nil)
	must(e)
	const central = "https://console.example.org"
	const host = "guide.example.com"
	const origin = "https://" + host
	var proof string
	s := New(Deps{DB: manager, Identity: ident, Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nSAKURA_WIKI_PLATFORM_ORIGIN="+central+"\n"), ControlPlane: true, Logger: webTestLogger(), WikiDomainLookup: func(_ context.Context, name string) ([]string, error) {
		if name != "_sakura-wiki."+host+"." {
			t.Fatal("unexpected DNS name")
		}
		return []string{proof}, nil
	}})
	space, e := s.deps.WikiSpaces.Create(owner, tenant.DefaultCommunityID, "manual", "Manual")
	must(e)
	_, e = s.deps.WikiSpaces.Update(owner, tenant.DefaultCommunityID, space.ID, space.Version, space.Name, true)
	must(e)
	call := func(method, target, from string, body any, want int, cookies ...*http.Cookie) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		data, e := json.Marshal(body)
		must(e)
		req := httptest.NewRequest(method, target, bytes.NewReader(data))
		req.Header.Set("Origin", from)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", local.CSRFToken)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s returned %d/%s; want %d", method, req.URL.Path, w.Code, w.Header().Get("Content-Type"), want)
		}
		var result map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &result)
		if envelope, ok := result["data"].(map[string]any); ok {
			result = envelope
		}
		return w, result
	}
	cookie := &http.Cookie{Name: cookieNameHTTPS, Value: local.AccessToken}
	path := central + "/api/v1/communities/" + tenant.DefaultCommunityID + "/wiki-spaces/" + space.ID + "/domain"
	_, pending := call("PUT", path, central, map[string]string{"host": host}, 200, cookie)
	proof, _ = pending["value"].(string)
	if !strings.HasPrefix(proof, "sakura-wiki=") {
		t.Fatal("missing DNS proof")
	}
	call("GET", origin+"/_wiki/session", origin, nil, 404)
	call("POST", path, central, map[string]any{}, 200, cookie)
	_, status := call("GET", origin+"/_wiki/session", origin, nil, 200)
	if status["enabled"] != true || status["authenticated"] != false {
		t.Fatal("incorrect anonymous domain status")
	}
	call("GET", origin+"/api/v1/admin/operations", origin, nil, 404, cookie)
	call("GET", origin+"/api/public/w/other", origin, nil, 404)
	call("POST", origin+"/_wiki/start", "https://alien.example.com", nil, 404)
	start, v := call("POST", origin+"/_wiki/start", origin, nil, 200)
	browser := start.Result().Cookies()[0]
	if !browser.Secure || !browser.HttpOnly || browser.Path != "/" || browser.Domain != "" {
		t.Fatal("invalid browser verifier cookie scope")
	}
	loc, e := url.Parse(v["location"].(string))
	must(e)
	if loc.Scheme+"://"+loc.Host != central || loc.Path != "/w-auth" {
		t.Fatal("invalid central handoff")
	}
	_, v = call("POST", central+"/api/v1/wiki-domains/authorize", central, map[string]string{"host": host, "challenge": loc.Query().Get("challenge")}, 200, cookie)
	loc, e = url.Parse(v["location"].(string))
	must(e)
	if loc.Host != host || loc.Path != "/_wiki/receive" || loc.RawQuery != "" || len(loc.Fragment) != 64 {
		t.Fatal("ticket audience")
	}
	post := map[string]string{"code": loc.Fragment}
	call("POST", origin+"/_wiki/exchange", origin, post, 403)
	confirmed, _ := call("POST", origin+"/_wiki/exchange", origin, post, 200, browser)
	var reader *http.Cookie
	for _, c := range confirmed.Result().Cookies() {
		if c.Name == domainReaderCookie {
			reader = c
		}
	}
	if reader == nil || !reader.HttpOnly || !reader.Secure || reader.Domain != "" {
		t.Fatal("missing first-party reader session")
	}
	call("POST", origin+"/_wiki/exchange", origin, post, 403, browser)
	_, v = call("GET", origin+"/_wiki/session", origin, nil, 200, reader)
	if v["authenticated"] != true {
		t.Fatal("domain reader missing")
	}
	call("POST", origin+"/_wiki/logout", origin, nil, 204, reader)
	_, v = call("GET", origin+"/_wiki/session", origin, nil, 200, reader)
	if v["authenticated"] != false {
		t.Fatal("logout was not persistent")
	}
	t.Run("authorized_member_can_switch_and_complete_domain_sign_in", func(t *testing.T) {
		ctx := t.Context()
		other, _, err := tenantstore.NewRepository(pdb).CreateTenant(ctx, "domain-other", "Other workspace", "en-US", "UTC")
		must(err)
		outsiderID := database.NewUUIDv7Hex()
		_, err = raw.ExecContext(ctx, `INSERT INTO platform_users(id,username,display_name) VALUES(?,?,'Outsider')`, outsiderID, "domain_outsider")
		must(err)
		for _, id := range []string{user.UserID, outsiderID} {
			_, err = raw.ExecContext(ctx, `INSERT INTO tenant_members(tenant_id,user_id,role,status)
				VALUES(?,?,'tenant_owner','active')`, other.ID, id)
			must(err)
		}
		member := *user
		member.TenantID = other.ID
		memberSession, err := ident.IssueSessionForPrincipal(ctx, member, "192.0.2.1", "fixture")
		must(err)
		outsiderSession, err := ident.IssueSessionForPrincipal(ctx, identity.Principal{
			UserID: outsiderID, TenantID: other.ID, Username: "domain_outsider", Roles: []string{tenant.RoleTenantOwner},
		}, "192.0.2.1", "fixture")
		must(err)
		_, err = raw.ExecContext(ctx, `UPDATE tenants SET status='cooling' WHERE id=?`, other.ID)
		must(err)
		s.deps.TenantLifecycle = lifecycle.New(pdb, database.DialectMySQL, nil, "", nil, "")
		defer func() { s.deps.TenantLifecycle = nil }()
		start, payload := call("POST", origin+"/_wiki/start", origin, nil, 200)
		proofCookie := start.Result().Cookies()[0]
		handoff, err := url.Parse(payload["location"].(string))
		must(err)
		challenge := handoff.Query().Get("challenge")
		authBody := map[string]string{"host": host, "challenge": challenge}
		send := func(method, path, csrf string, body any, want int, cookies ...*http.Cookie) *httptest.ResponseRecorder {
			t.Helper()
			bodyJSON, err := json.Marshal(body)
			must(err)
			req := httptest.NewRequestWithContext(ctx, method, central+path, bytes.NewReader(bodyJSON))
			req.Header.Set("Origin", central)
			req.Header.Set("Content-Type", "application/json")
			if csrf != "" {
				req.Header.Set("X-CSRF-Token", csrf)
			}
			for _, c := range cookies {
				req.AddCookie(c)
			}
			out := httptest.NewRecorder()
			s.ServeHTTP(out, req)
			if out.Code != want {
				t.Fatalf("%s %s returned %d, want %d: %s", method, path, out.Code, want, out.Body.String())
			}
			return out
		}
		const authorize = "/api/v1/wiki-domains/authorize"
		const switchPath = "/api/v1/team/switch"
		target := tenant.DefaultTenantID
		outsiderCookie := &http.Cookie{Name: cookieNameHTTPS, Value: outsiderSession.AccessToken}
		noAccess := send("POST", authorize, outsiderSession.CSRFToken, authBody, 403, outsiderCookie)
		if strings.Contains(noAccess.Body.String(), target) || len(noAccess.Result().Cookies()) != 0 {
			t.Fatal("authorization disclosed a target or changed the outsider session")
		}
		foreignCookie := &http.Cookie{Name: cookieNameHTTPS, Value: memberSession.AccessToken}
		send("POST", authorize, "wrong-session-token", authBody, 403, foreignCookie)
		choice := send("POST", authorize, memberSession.CSRFToken, authBody, 409, foreignCookie)
		var offer struct {
			Code   string            `json:"code"`
			Params map[string]string `json:"params"`
		}
		must(json.Unmarshal(choice.Body.Bytes(), &offer))
		if offer.Code != "WIKI_TENANT_SELECTION_REQUIRED" || offer.Params["tenant_id"] != target ||
			len(choice.Result().Cookies()) != 0 || strings.Contains(choice.Body.String(), "/_wiki/receive") {
			t.Fatal("mismatch did not return a verified switch offer without issuing a ticket")
		}
		switchBody := map[string]string{"tenant_id": target}
		send("POST", switchPath, "wrong-session-token", switchBody, 403, foreignCookie)
		send("POST", switchPath, outsiderSession.CSRFToken, switchBody, 403, outsiderCookie)
		switched := send("POST", switchPath, memberSession.CSRFToken, switchBody, 200, foreignCookie)
		var active, refresh *http.Cookie
		for _, c := range switched.Result().Cookies() {
			if c.Name == cookieNameHTTPS && c.Secure && c.HttpOnly {
				active = c
			}
			if c.Name == cookieRefreshHTTPS && c.Secure && c.HttpOnly {
				refresh = c
			}
		}
		if active == nil || refresh == nil || active.Value == memberSession.AccessToken || refresh.Value == memberSession.RefreshToken {
			t.Fatal("explicit tenant switch did not rotate both central cookies")
		}
		if stale, err := ident.VerifyAccessSession(ctx, memberSession.AccessToken); err == nil && stale != nil {
			t.Fatal("the prior tenant session remains usable")
		}
		current := send("GET", "/api/v1/auth/session", "", nil, 200, active)
		var state struct {
			Data struct {
				UserID   string `json:"user_id"`
				TenantID string `json:"tenant_id"`
				CSRF     string `json:"csrf_token"`
			} `json:"data"`
		}
		must(json.Unmarshal(current.Body.Bytes(), &state))
		if state.Data.UserID != member.UserID || state.Data.TenantID != target || state.Data.CSRF == "" || state.Data.CSRF == memberSession.CSRFToken {
			t.Fatal("the rotated session has the wrong identity, tenant or CSRF token")
		}
		send("POST", authorize, memberSession.CSRFToken, authBody, 403, active)
		authorized := send("POST", authorize, state.Data.CSRF, authBody, 200, active)
		var result struct {
			Data struct{ Location string }
		}
		must(json.Unmarshal(authorized.Body.Bytes(), &result))
		receive, err := url.Parse(result.Data.Location)
		must(err)
		if receive.Host != host || receive.Path != "/_wiki/receive" || receive.RawQuery != "" || len(receive.Fragment) != 64 {
			t.Fatal("the switched session did not receive a ticket for the original browser handoff")
		}
		exchanged, _ := call("POST", origin+"/_wiki/exchange", origin, map[string]string{"code": receive.Fragment}, 200, proofCookie)
		var domainReader *http.Cookie
		for _, c := range exchanged.Result().Cookies() {
			if c.Name == domainReaderCookie && c.Secure && c.HttpOnly && c.Domain == "" {
				domainReader = c
			}
		}
		if domainReader == nil {
			t.Fatal("ticket exchange did not create a first-party reader")
		}
		_, status := call("GET", origin+"/_wiki/session", origin, nil, 200, domainReader)
		if status["authenticated"] != true {
			t.Fatal("the authorized multi-tenant member cannot use the domain session")
		}
		send("POST", switchPath, state.Data.CSRF, map[string]string{"tenant_id": other.ID}, 200, active)
		_, status = call("GET", origin+"/_wiki/session", origin, nil, 200, domainReader)
		if status["authenticated"] != false {
			t.Fatal("switching away left an active reader attached to the revoked parent")
		}
	})
	t.Run("disabled_origin_preserves_host_isolation", func(t *testing.T) {
		// An expired binding should still reserve its hostname even though
		// the normal Wiki reader would not resolve it.
		if _, err := raw.ExecContext(t.Context(), `UPDATE wiki_space_domains SET verified_at=0 WHERE tenant_id=? AND hostname=?`,
			tenant.DefaultTenantID, host); err != nil {
			t.Fatal(err)
		}
		server := func(mode, platformOrigin string) *Server {
			return New(Deps{
				DB: manager, Identity: ident, WikiSpaces: s.deps.WikiSpaces, ControlPlane: true, Logger: webTestLogger(),
				Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE="+mode+"\nSAKURA_WIKI_PLATFORM_ORIGIN="+platformOrigin+
					"\nSAKURA_METRICS_TOKEN=wiki-domain-metrics-fixture\n"),
			})
		}
		check := func(ctx context.Context, reader *Server, target string, status int) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			req.AddCookie(cookie)
			got := httptest.NewRecorder()
			reader.ServeHTTP(got, req)
			if got.Code != status {
				t.Fatalf("GET %s returned %d, want %d: %s", target, got.Code, status, got.Body)
			}
			return got
		}
		for _, platformOrigin := range []string{"", "http://console.example.org"} {
			disabled := server("saas", platformOrigin)
			const sessionPath = "/api/v1/auth/session"
			check(t.Context(), disabled, origin+sessionPath, http.StatusNotFound)
			check(t.Context(), disabled, "https://"+strings.ToUpper(host)+".:8443"+sessionPath, http.StatusNotFound)
			centralSession := check(t.Context(), disabled, central+sessionPath, http.StatusOK)
			if !strings.Contains(centralSession.Body.String(), `"authenticated":true`) {
				t.Fatal("unregistered console host did not accept the existing platform session")
			}
			check(t.Context(), disabled, "https://sub."+host+"/api/health/live", http.StatusOK)

			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			uncertain := check(canceled, disabled, origin+sessionPath, http.StatusServiceUnavailable)
			if uncertain.Header().Get("Cache-Control") != "no-store" ||
				!strings.Contains(uncertain.Body.String(), "WIKI_DOMAIN_LOOKUP_UNAVAILABLE") {
				t.Fatalf("unavailable hostname verification lacked safe diagnostics: %s", uncertain.Body)
			}
			check(canceled, disabled, "http://127.0.0.1:8081/api/health/live", http.StatusOK)
			check(canceled, disabled, origin+"/api/health/live", http.StatusOK)
			check(canceled, disabled, origin+"/metrics", http.StatusUnauthorized)
			req := httptest.NewRequestWithContext(canceled, http.MethodGet, origin+"/metrics", nil)
			req.Header.Set("Authorization", "Bearer wiki-domain-metrics-fixture")
			metrics := httptest.NewRecorder()
			disabled.ServeHTTP(metrics, req)
			if metrics.Code != http.StatusOK || !strings.Contains(metrics.Body.String(), "sakura_operations_snapshot_up 0") {
				t.Fatalf("authenticated metrics were unavailable with the Wiki origin disabled: %d %s", metrics.Code, metrics.Body)
			}
		}
		check(t.Context(), server("self_hosted", ""), origin+"/api/health/live", http.StatusOK)
	})
	due := func() {
		t.Helper()
		_, e := raw.ExecContext(ctx, `UPDATE wiki_space_domains SET check_after=0 WHERE tenant_id=? AND hostname=?`, tenant.DefaultTenantID, host)
		must(e)
	}
	due()
	worked, e := s.deps.WikiSpaces.CheckNextDomain(ctx, s.deps.WikiDomainLookup)
	must(e)
	if !worked {
		t.Fatal("missing scheduled proof renewal")
	}
	call("GET", origin+"/_wiki/session", origin, nil, 200)
	due()
	proof = "replaced"
	worked, e = s.deps.WikiSpaces.CheckNextDomain(ctx, s.deps.WikiDomainLookup)
	must(e)
	if !worked {
		t.Fatal("missing withdrawn domain")
	}
	call("DELETE", path, central, nil, 200, cookie)
	call("GET", origin+"/_wiki/session", origin, nil, 404)
}
