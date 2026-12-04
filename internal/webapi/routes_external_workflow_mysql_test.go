// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/integrations"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLExternalWorkflowHTTPStopsRevokedGeneration(t *testing.T) {
	raw := isolatedMySQLWikiStore(t).DB
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(err)
	_, err = runner.Apply(t.Context(), raw)
	must(err)
	pdb := database.NewPlatformDB(raw)
	users := identity.NewService(pdb, database.DialectMySQL)
	owner, err := users.SetupLocalAdmin(t.Context(), "externalflowowner", "fixture", "ExamplePassword123")
	must(err)
	scope := tenant.DefaultSelfHostedContext(owner.UserID, "en-US")
	ctx := tenant.WithContext(t.Context(), scope)
	cid := scope.CommunityID
	repo := tenantstore.NewRepository(pdb)
	asset, err := repo.BindManagedChat(ctx, cid, -1009876543244, tenant.ChatTypeChannel, "Fixture", "")
	must(err)
	keys := integrations.New(pdb, database.DialectMySQL, nil)
	flows := automation.New(pdb, database.DialectMySQL, nil)
	rule, err := flows.Save(ctx, cid, "", 0, true, automation.Definition{
		Name: "External run", Trigger: automation.External, Then: []automation.Step{{Kind: "notice", Text: "Fixture notice"}},
	})
	must(err)
	key, token, err := keys.CreateKey(ctx, cid, "Fixture key", []string{"workflows.run"}, 0)
	must(err)
	mux := http.NewServeMux()
	s := &Server{deps: Deps{Integrations: keys, Workflows: flows}}
	s.registerIntegrationRoutes(mux)
	submit := func(token, idem string, status int) string {
		t.Helper()
		body := strings.NewReader(`{"managed_chat_id":"` + asset.ID + `"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/external/communities/"+cid+"/workflows/"+rule.ID+"/runs", body)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", idem)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("external run returned %d, want %d: %s", w.Code, status, w.Body.String())
		}
		if status != http.StatusOK {
			return ""
		}
		var response struct{ Data struct{ ID string } }
		must(json.Unmarshal(w.Body.Bytes(), &response))
		if response.Data.ID == "" || strings.Contains(w.Body.String(), "Generation") || strings.Contains(w.Body.String(), "fingerprint") {
			t.Fatal("unexpected public run response", w.Body.String())
		}
		return response.Data.ID
	}
	old := submit(token, "same-request", http.StatusOK)
	next, err := keys.Rotate(ctx, cid, key.ID, false)
	must(err)
	submit(token, "old-token", http.StatusUnauthorized)
	if id := submit(next, "same-request", http.StatusOK); id != old {
		t.Fatalf("rotation repeated the same API request: %s != %s", id, old)
	}
	live := submit(next, "different-request", http.StatusOK)
	for range 2 {
		worked, err := flows.ProcessOne(t.Context())
		must(err)
		if !worked {
			t.Fatal("expected a runnable workflow")
		}
	}
	for id, want := range map[string]string{old: "cancelled", live: "done"} {
		var state string
		must(raw.QueryRowContext(ctx, `SELECT state FROM workflow_runs WHERE tenant_id=? AND id=?`, scope.TenantID, id).Scan(&state))
		if state != want {
			t.Fatalf("run state %s, want %s", state, want)
		}
	}
	var actions int
	must(raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflow_actions WHERE tenant_id=? AND run_id IN (?,?)`, scope.TenantID, old, live).Scan(&actions))
	if actions != 1 {
		t.Fatalf("expected one action, got %d", actions)
	}
}
