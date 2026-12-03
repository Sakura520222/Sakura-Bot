// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/agentruntime"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLTenantAgentHTTPIsolation(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(err)
	runner.LockName = "agent-http-" + database.NewUUIDv7Hex()
	_, err = runner.Apply(ctx, raw)
	must(err)

	mgr := &db.Manager{DB: raw}
	repo := tenantstore.NewRepository(mgr.PlatformDB())
	ident := identity.NewService(mgr.PlatformDB(), database.DialectMySQL)
	plannerCalls := 0
	agents := agentruntime.New(mgr.PlatformDB(), database.DialectMySQL, func(context.Context, agentruntime.PlanInput) (agentruntime.PlanResult, error) {
		plannerCalls++
		return agentruntime.PlanResult{Text: "fixture reply"}, nil
	})
	s := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), DB: mgr,
		Identity: ident, TenantRepo: repo, Agents: agents, Logger: webTestLogger()})
	t.Cleanup(s.ClosePrivateKnowledge)

	seed := func(slug string, chatID int64) (*identity.SessionTokens, *tenant.ManagedChat) {
		t.Helper()
		workspace, community, err := repo.CreateTenant(ctx, slug, slug, "en-US", "UTC")
		must(err)
		uid := database.NewUUIDv7Hex()
		_, err = raw.ExecContext(ctx, `INSERT INTO platform_users(id,username,display_name) VALUES(?,?,?)`, uid, slug, slug)
		must(err)
		_, err = raw.ExecContext(ctx, `INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')`, workspace.ID, uid)
		must(err)
		owner := tenant.WithContext(ctx, tenant.Context{TenantID: workspace.ID, CommunityID: community.ID, ActorID: uid, Roles: []string{tenant.RoleTenantOwner}})
		asset, err := repo.BindManagedChat(owner, community.ID, chatID, tenant.ChatTypeChannel, slug, "")
		must(err)
		must(agents.Configure(owner, community.ID, agentruntime.Policy{Enabled: true, Model: "fixture", MaxSteps: 3, Timeout: 60}))
		enabled := true
		_, err = s.billingSvc.UpdateAccountSettings(owner, billing.AccountSettingsPatch{AIEnabled: &enabled})
		must(err)
		tokens, err := ident.IssueSessionForPrincipal(ctx, identity.Principal{UserID: uid, TenantID: workspace.ID, Username: slug, Roles: []string{tenant.RoleTenantOwner}}, "192.0.2.8", "agent fixture")
		must(err)
		return tokens, asset
	}
	local, localAsset := seed("agent-http-a", -1001234501101)
	foreign, foreignAsset := seed("agent-http-b", -1001234501102)
	localRuns := "/api/v1/communities/" + localAsset.CommunityID + "/agent/runs"
	foreignRuns := "/api/v1/communities/" + foreignAsset.CommunityID + "/agent/runs"
	request := func(who *identity.SessionTokens, method, path string, body []byte, want int, code string) []byte {
		t.Helper()
		const origin = "https://console.example.test"
		r := httptest.NewRequest(method, origin+path, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		r.Header.Set("X-CSRF-Token", who.CSRFToken)
		r.Header.Set("X-Tenant-ID", who.Principal.TenantID)
		r.Header.Set("Idempotency-Key", "agent-http-fixture")
		r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: who.AccessToken})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want || code != "" && !strings.Contains(w.Body.String(), code) {
			t.Fatalf("%s %s returned %d %s, want %d %s", method, path, w.Code, w.Body, want, code)
		}
		return w.Body.Bytes()
	}
	body, err := json.Marshal(agentruntime.StartRequest{Asset: foreignAsset.ID, Instruction: "Inspect the channel", Version: 1, PriceVersion: "v1"})
	must(err)
	request(local, http.MethodPost, localRuns, body, http.StatusNotFound, "AGENT_NOT_FOUND")
	request(local, http.MethodPost, foreignRuns, body, http.StatusForbidden, "AGENT_DENIED")
	var runs, steps int
	must(raw.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM agent_runs), (SELECT COUNT(*) FROM agent_steps)`).Scan(&runs, &steps))
	if worked, err := agents.ProcessOne(ctx); err != nil || worked || plannerCalls != 0 || runs != 0 || steps != 0 {
		t.Fatalf("rejected requests left agent work: runs=%d steps=%d worked=%t planner=%d err=%v", runs, steps, worked, plannerCalls, err)
	}

	var created struct{ Data struct{ ID string } }
	must(json.Unmarshal(request(foreign, http.MethodPost, foreignRuns, body, http.StatusAccepted, ""), &created))
	if created.Data.ID == "" {
		t.Fatal("the owner could not queue the same asset")
	}
	request(local, http.MethodGet, localRuns+"/"+created.Data.ID, nil, http.StatusNotFound, "AGENT_NOT_FOUND")
	var detail struct{ Data agentruntime.Detail }
	must(json.Unmarshal(request(foreign, http.MethodGet, foreignRuns+"/"+created.Data.ID, nil, http.StatusOK, ""), &detail))
	if run := detail.Data.Run; run.ID != created.Data.ID || run.AssetID != foreignAsset.ID || run.State != "queued" || plannerCalls != 0 {
		t.Fatalf("owner did not read back the queued run: %+v, planner=%d", run, plannerCalls)
	}
}
