// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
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

	t.Run("verified_access_scope", func(t *testing.T) {
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		_, token, err := keys.CreateKey(ctx, cid, "Asset audit fixture", []string{"assets.read"}, 0)
		must(err)
		// Keep the public key ID valid, and invalidate only the secret.
		badToken := token[:len(token)-1] + "0"
		if badToken == token {
			badToken = token[:len(token)-1] + "1"
		}
		opts := logging.DefaultMainOptions()
		opts.BaseLogFilePath = filepath.Join(t.TempDir(), "external.log")
		opts.LogToConsole = false
		logger, handler, logPath, err := logging.SetupMain(opts)
		must(err)
		defer handler.Close()
		server := New(Deps{
			Config: webTestConfig(t), Logger: logger, TenantRepo: repo, Integrations: keys,
		})
		const forgedTrace = "forged-external-request-trace"
		const forgedTenant = "forged-external-tenant"
		const canary = "private-external-query"
		path := "/api/v1/external/communities/" + cid + "/managed-chats?ticket=" + canary
		request := func(secret string, status int) string {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+secret)
			req.Header.Set("X-Tenant-ID", forgedTenant)
			req.Header.Set(requestIDHeader, forgedTrace)
			res := httptest.NewRecorder()
			server.ServeHTTP(res, req)
			var envelope struct {
				RequestID string `json:"request_id"`
				Data      struct{ Items []tenant.ManagedChat }
			}
			must(json.Unmarshal(res.Body.Bytes(), &envelope))
			if res.Code != status || len(envelope.RequestID) != 32 || res.Header().Get(requestIDHeader) != envelope.RequestID {
				t.Fatalf("external request: HTTP %d, trace %q", res.Code, envelope.RequestID)
			}
			if status == http.StatusOK && (len(envelope.Data.Items) != 1 || envelope.Data.Items[0].ID != asset.ID) {
				t.Fatal("authorized external key did not reach the scoped route")
			}
			return envelope.RequestID
		}
		authorizedTrace := request(token, http.StatusOK)
		rejectedTrace := request(badToken, http.StatusUnauthorized)
		if authorizedTrace == rejectedTrace {
			t.Fatal("independent external requests shared a trace ID")
		}
		logged, err := os.ReadFile(logPath)
		must(err)
		output := string(logged)
		for _, value := range []string{token, badToken, forgedTrace, forgedTenant, canary} {
			if strings.Contains(output, value) {
				t.Fatal("external access log disclosed caller data")
			}
		}
		for _, expected := range []string{
			"tenant_id=" + scope.TenantID + " community_id=" + cid + " actor_id=" + owner.UserID + " trace_id=" + authorizedTrace,
			`tenant_id="" community_id="" actor_id="" trace_id=` + rejectedTrace,
			`route="GET /api/v1/external/communities/{community_id}/managed-chats"`,
		} {
			if !strings.Contains(output, expected) {
				t.Fatalf("missing %q in external request log: %s", expected, output)
			}
		}
	})
}
