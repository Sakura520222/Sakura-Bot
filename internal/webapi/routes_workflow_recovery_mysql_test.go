// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLWorkflowRecoveryHTTP(t *testing.T) {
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
	_, err = runner.Apply(ctx, raw)
	must(err)
	mgr := &db.Manager{DB: raw}
	pdb := mgr.PlatformDB()
	ident := identity.NewService(pdb, database.DialectMySQL)
	principal, err := ident.SetupLocalAdmin(ctx, "workflowrecovery", "Recovery fixture", "ExamplePassword123")
	must(err)
	session, err := ident.IssueSessionForPrincipal(ctx, *principal, "192.0.2.8", "Recovery fixture")
	must(err)
	scope := tenant.DefaultSelfHostedContext(principal.UserID, "en-US")
	owner := tenant.WithContext(ctx, scope)
	cid := scope.CommunityID
	repo := tenantstore.NewRepository(pdb)
	asset, err := repo.BindManagedChat(owner, cid, -1009876543261, tenant.ChatTypeChannel, "Blocked fixture", "")
	must(err)
	other, err := repo.BindManagedChat(owner, cid, -1009876543262, tenant.ChatTypeChannel, "Independent fixture", "")
	must(err)
	flows := automation.New(pdb, database.DialectMySQL, nil)
	s := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), DB: mgr,
		Identity: ident, TenantRepo: repo, Workflows: flows, Logger: webTestLogger()})
	t.Cleanup(s.ClosePrivateKnowledge)
	base := "/api/v1/communities/" + cid + "/workflows"
	request := func(method, path, body string, status int) []byte {
		t.Helper()
		const origin = "https://console.example.test"
		req := httptest.NewRequest(method, origin+base+path, strings.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", session.CSRFToken)
		req.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: session.AccessToken})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body.String(), status)
		}
		return w.Body.Bytes()
	}
	one := func() {
		t.Helper()
		if worked, err := flows.ProcessOne(ctx); !worked || err != nil {
			t.Fatalf("workflow worker: worked=%t err=%v", worked, err)
		}
	}
	page := func() automation.BlockingHeadPage {
		t.Helper()
		var response struct{ Data automation.BlockingHeadPage }
		must(json.Unmarshal(request("GET", "/blocking", "", 200), &response))
		if !response.Data.CanDecide {
			t.Fatal("owner cannot manage recovery queue")
		}
		return response.Data
	}
	requireHead := func(id, state, reason string, step int) {
		t.Helper()
		items := page().Items
		if len(items) != 1 || items[0].ID != id || items[0].State != state || items[0].Step != step || items[0].Reason != reason {
			t.Fatalf("unexpected recovery head: %+v", items)
		}
	}
	rule, err := flows.Save(owner, cid, "", 0, true, automation.Definition{
		Name: "Two approvals", Trigger: automation.Manual, Then: []automation.Step{{Kind: "approval"}, {Kind: "approval"}},
	})
	must(err)
	run, err := flows.Start(owner, cid, rule.ID, asset.ID, "approval")
	must(err)
	decision := "/runs/" + run + "/decision"
	one()
	requireHead(run, "approval", "", 0)
	request("GET", "/blocking?after=invalid", "", 422)
	request("POST", decision, `{"decision":"approve"}`, 409)
	request("POST", decision, `{"decision":"approve","expected_step":0}`, 200)
	one()
	one()
	requireHead(run, "approval", "", 1)
	request("POST", decision, `{"decision":"approve","expected_step":0}`, 409)
	requireHead(run, "approval", "", 1)
	request("POST", decision, `{"decision":"approve","expected_step":1}`, 200)
	one()
	if len(page().Items) != 0 {
		t.Fatal("resolved approval still blocks the queue")
	}

	def := automation.Definition{Name: "Recover definition", Trigger: automation.Manual, Then: []automation.Step{{Kind: "notice", Text: "Fixture"}}}
	old, err := flows.Save(owner, cid, "", 0, true, def)
	must(err)
	unavailable, err := flows.Start(owner, cid, old.ID, asset.ID, "unavailable")
	must(err)
	_, err = flows.Save(owner, cid, old.ID, old.Version, true, def)
	must(err)
	_, err = raw.ExecContext(ctx, `DELETE FROM workflow_versions WHERE tenant_id=? AND workflow_id=? AND version=?`, scope.TenantID, old.ID, old.Version)
	must(err)
	one()
	requireHead(unavailable, "failed", "definition_unavailable", 0)
	follower, err := flows.Start(owner, cid, old.ID, asset.ID, "follower")
	must(err)
	independent, err := flows.Start(owner, cid, old.ID, other.ID, "independent")
	must(err)
	state := func(id string) string {
		t.Helper()
		var value string
		must(raw.QueryRowContext(ctx, `SELECT state FROM workflow_runs WHERE tenant_id=? AND id=?`, scope.TenantID, id).Scan(&value))
		return value
	}
	one()
	if state(independent) != "done" || state(follower) != "queued" {
		t.Fatal("unavailable definition affected partition ordering")
	}
	request("POST", "/runs/"+unavailable+"/decision", `{"decision":"cancel"}`, 200)
	one()
	if state(follower) != "done" || len(page().Items) != 0 {
		t.Fatal("cancel did not release the next ordered run")
	}
}
