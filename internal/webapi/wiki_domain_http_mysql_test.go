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
