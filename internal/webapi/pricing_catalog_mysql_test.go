// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLModelPoolPricingCatalog(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	mgr := &db.Manager{DB: raw}
	pdb := mgr.PlatformDB()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	migrations := tenantstore.P0Migrations()
	run, e := database.NewMigrationRunner(migrations[:len(migrations)-1]...)
	must(e)
	run.LockName = "catalog-" + database.NewUUIDv7Hex()
	_, e = run.Apply(ctx, raw)
	must(e)
	run, e = database.NewMigrationRunner(migrations...)
	must(e)
	run.LockName = "catalog-" + database.NewUUIDv7Hex()
	_, e = run.Apply(ctx, raw)
	must(e)
	must(mgr.EnsureAuditSchema(ctx))
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nSAKURA_PLATFORM_AI_API_KEY=legacy-fixture-key\nSAKURA_PLATFORM_AI_BASE_URL=https://other.example.com/v1\nSAKURA_PLATFORM_AI_MODEL=old-environment-model\n")
	ident := identity.NewService(pdb, database.DialectMySQL)
	p, e := ident.SetupLocalAdmin(ctx, "model_ops", "Model operator", "SyntheticPass2026!")
	must(e)
	tok, e := ident.IssueSessionForPrincipal(ctx, *p, "192.0.2.1", "fixture")
	must(e)
	owner := &http.Cookie{Name: cookieNameHTTPS, Value: tok.AccessToken}
	uid := database.NewUUIDv7Hex()
	_, e = raw.ExecContext(ctx, "INSERT INTO platform_users(id,username,display_name) VALUES(?,?,'fixture')", uid, uid)
	must(e)
	_, e = raw.ExecContext(ctx, "INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_admin','active')", tenant.DefaultTenantID, uid)
	must(e)
	other, e := ident.IssueSessionForPrincipal(ctx, identity.Principal{UserID: uid, TenantID: tenant.DefaultTenantID, Roles: []string{tenant.RoleTenantAdmin}}, "192.0.2.2", "fixture")
	must(e)
	member := &http.Cookie{Name: cookieNameHTTPS, Value: other.AccessToken}
	srv := New(Deps{DB: mgr, Config: cfg, Identity: ident, TenantRepo: tenantstore.NewRepository(pdb), ControlPlane: true, Logger: webTestLogger()})
	call := func(method, path string, c *http.Cookie, body any, status int, headers ...[2]string) []byte {
		t.Helper()
		data, e := json.Marshal(body)
		must(e)
		r := httptest.NewRequest(method, "https://console.example.com"+path, bytes.NewReader(data))
		r.Header.Set("Origin", "https://console.example.com")
		r.Header.Set("Content-Type", "application/json")
		for _, h := range headers {
			r.Header.Set(h[0], h[1])
		}
		if c != nil {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: got HTTP %d want %d", method, path, w.Code, status)
		}
		return w.Body.Bytes()
	}
	const catalog = "/api/v1/admin/model-prices/catalog"
	const pool = "/api/ai/providers"
	call("GET", catalog, nil, nil, 401)
	call("GET", catalog, member, nil, 403)
	call("GET", pool, member, nil, 403)
	call("GET", pool, owner, nil, 200)
	view, e := cfg.PublicAIProviders()
	must(e)
	provider := map[string]any{"name": "Existing provider", "base_url": "https://private-endpoint.example/v1", "api_key": "configured-secret", "provider": "openai", "models": map[string]any{"configured-model": map[string]any{}, "Configured-model": map[string]any{}, "another-model": map[string]any{}}}
	payload := map[string]any{"revision": view.Revision, "version": 2, "vision": map[string]any{}, "providers": map[string]any{"existing": provider}, "routing": map[string]any{"assistant": map[string]any{"provider_id": "existing", "model_id": "configured-model"}}}
	call("PUT", pool, member, payload, 403)
	call("PUT", pool, owner, payload, 200)
	data := call("GET", catalog, owner, nil, 200)
	var result struct {
		Data struct{ Items []platformPricingModel }
	}
	must(json.Unmarshal(data, &result))
	if len(result.Data.Items) != 3 || result.Data.Items[2].Model != "configured-model" {
		t.Fatal("saved pool selection missing from pricing catalog")
	}
	for _, s := range []string{"old-environment-model", "private-endpoint", "secret", "api_key", "price_version"} {
		if strings.Contains(string(data), s) {
			t.Fatal("unexpected credentials or stale settings in catalog")
		}
	}
	if m := srv.platformModel(); m.Model != "configured-model" || m.APIKey != "configured-secret" {
		t.Fatal("platform pricing and execution use different models")
	}

	const prices = "/api/v1/admin/model-prices"
	terms := map[string]any{"model": "configured-model", "input_micros_per_1m": 1000000,
		"output_micros_per_1m": 2000000, "min_reserve_micros": 5000}
	terms["model"] = "old-environment-model"
	call("POST", prices, owner, terms, 400)
	terms["model"] = "configured-model"
	call("POST", prices, member, terms, 403)
	save := func(key string, precondition [2]string) (p billing.ModelPrice) {
		t.Helper()
		var body struct{ Data billing.ModelPrice }
		raw := call("POST", prices, owner, terms, 200, [2]string{"Idempotency-Key", key}, precondition)
		must(json.Unmarshal(raw, &body))
		if body.Data.Model != "configured-model" || !inferenceID.MatchString(body.Data.PriceVersion) {
			t.Fatal("the backend did not allocate a price snapshot")
		}
		return body.Data
	}
	unpriced := [2]string{"If-None-Match", "*"}
	first := save("create", unpriced)
	expect := [2]string{"If-Match", `"` + first.PriceVersion + `"`}
	if save("same-values", expect).PriceVersion != first.PriceVersion {
		t.Fatal("an unchanged price invalidated the current quote")
	}
	terms["input_micros_per_1m"] = 3000000
	second := save("adjust", expect)
	if second.PriceVersion == first.PriceVersion {
		t.Fatal("the adjusted price overwrote its previous snapshot")
	}
	call("POST", prices, owner, terms, 412, expect)
	terms["input_micros_per_1m"] = 1000000
	if save("create", unpriced).PriceVersion != first.PriceVersion || save("same-values", expect).PriceVersion != first.PriceVersion {
		t.Fatal("retrying a previously saved price lost the original result")
	}
	active, err := srv.billingSvc.ActiveModelPrice(ctx, "platform", first.Model)
	must(err)
	if active != second {
		t.Fatal("a retry changed the active price")
	}
	var listed struct {
		Data struct{ Items []billing.ModelPrice }
	}
	must(json.Unmarshal(call("GET", prices, owner, nil, 200), &listed))
	if len(listed.Data.Items) != 1 || listed.Data.Items[0] != second {
		t.Fatal("the price list did not return only the current price")
	}
	different := billing.ModelPrice{Model: "Configured-model", Provider: "platform", InputMicrosPer1M: 4000000, MinReserveMicros: 5000}
	empty := ""
	// Separate services model concurrent requests handled by different replicas.
	replica := billing.NewService(pdb, database.DialectMySQL)
	errs := make([]error, 2)
	var writes sync.WaitGroup
	for i, service := range []*billing.Service{srv.billingSvc, replica} {
		writes.Go(func() {
			_, errs[i] = service.SaveModelPrice(ctx, different, billing.PriceSaveOptions{Expected: &empty})
		})
	}
	writes.Wait()
	if (errs[0] == nil) == (errs[1] == nil) ||
		(errs[0] != nil && errs[0] != billing.ErrPricePrecondition) ||
		(errs[1] != nil && errs[1] != billing.ErrPricePrecondition) {
		t.Fatalf("simultaneous first saves did not serialize: %v", errs)
	}
	active, err = srv.billingSvc.ActiveModelPrice(ctx, "platform", "Configured-model")
	must(err)
	if active.InputMicrosPer1M != different.InputMicrosPer1M {
		t.Fatal("case-distinct model did not receive its own price")
	}
	active, err = srv.billingSvc.ActiveModelPrice(ctx, "platform", "configured-model")
	must(err)
	if active != second {
		t.Fatal("another configured model replaced the current price")
	}

	reviewID := database.NewUUIDv7Hex()
	// Deterministic history for a V9 call, before and after a price change.
	_, e = raw.ExecContext(ctx, "UPDATE model_prices SET created_at='2026-01-10 12:00:00' WHERE price_version=?", first.PriceVersion)
	must(e)
	_, e = raw.ExecContext(ctx, "UPDATE model_prices SET created_at='2026-01-20 12:00:00' WHERE price_version=?", second.PriceVersion)
	must(e)
	_, e = raw.ExecContext(ctx, "INSERT INTO billing_exposures (id,tenant_id,idempotency_key,model,expires_at) VALUES (?,?,?,?,'2026-01-15 13:00:00')", reviewID, tenant.DefaultTenantID, "completion:legacy-fixture", first.Model)
	must(e)
	_, e = raw.ExecContext(ctx, `INSERT INTO billing_inference_calls
		(id,tenant_id,billing_mode,provider,model,state,retry_at,created_at,updated_at)
		VALUES (?,?,'platform','platform',?,'review','2026-01-15 12:00:00','2026-01-15 12:00:00','2026-01-15 12:00:00')`, reviewID, tenant.DefaultTenantID, first.Model)
	must(e)
	review := "/api/v1/admin/inference-reviews/" + reviewID
	call("GET", review+"/prices", member, nil, 403)
	var history struct {
		Data struct{ Items []billing.ReviewPrice }
	}
	must(json.Unmarshal(call("GET", review+"/prices", owner, nil, 200), &history))
	if len(history.Data.Items) != 1 || history.Data.Items[0].ModelPrice != first {
		t.Fatal("review selected a price unavailable at admission")
	}
	decision := billing.ReviewDecision{Action: "settle", EvidenceRef: "fixture-invoice", Usage: &billing.ConfirmedUsage{Input: 10, Output: 3}}
	decision.PriceVersion = second.PriceVersion
	call("POST", review, owner, decision, 400)
	decision.PriceVersion = first.PriceVersion
	// The legacy exposure belongs to the original account and is charged its old price.
	accountCtx := tenant.WithContext(ctx, tenant.DefaultSelfHostedContext("fixture", "zh-CN"))
	_, _, e = srv.billingSvc.CreditTopUp(accountCtx, 10000, billing.LedgerTypeTopUp, "pricing-fixture", "", "")
	must(e)
	call("POST", review, owner, decision, 200)
	usage, e := srv.billingSvc.ListUsageRecords(accountCtx, 10)
	must(e)
	if len(usage) != 1 || usage[0].PriceVersion != first.PriceVersion || usage[0].TotalCostMicros != 16 {
		t.Fatal("the legacy call did not settle at the historical price")
	}
}
