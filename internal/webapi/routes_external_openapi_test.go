// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestSaaSExternalOpenAPIMountAndContract(t *testing.T) {
	type operation struct {
		Scope      string `json:"x-sakura-required-scope"`
		Parameters []struct {
			Name     string `json:"name"`
			In       string `json:"in"`
			Required bool   `json:"required"`
		} `json:"parameters"`
		Responses map[string]json.RawMessage `json:"responses"`
	}
	const base = "/api/v1/external/communities/{community_id}"
	for _, mode := range []struct {
		name         string
		controlPlane bool
	}{{"all-in-one", false}, {"control-plane", true}} {
		t.Run(mode.name, func(t *testing.T) {
			server := New(Deps{
				Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"),
				Logger: webTestLogger(), ControlPlane: mode.controlPlane,
			})
			response := webTestResponse(t, server, http.MethodGet, "/api/v1/external/openapi.json", "", "", http.StatusOK)
			if got := response.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
				t.Fatalf("OpenAPI content type = %q", got)
			}
			var spec struct {
				Version  string                                `json:"openapi"`
				Paths    map[string]map[string]json.RawMessage `json:"paths"`
				Security []map[string][]string                 `json:"security"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &spec); err != nil {
				t.Fatal(err)
			}
			if spec.Version != "3.1.0" || len(spec.Paths) != 3 || len(spec.Security) != 1 || spec.Security[0]["communityKey"] == nil {
				t.Fatalf("unexpected OpenAPI version, paths or security: %q, %d, %v", spec.Version, len(spec.Paths), spec.Security)
			}
			for _, route := range []struct{ method, path, scope string }{
				{http.MethodGet, base + "/managed-chats", "assets.read"},
				{http.MethodGet, base + "/workflows", "workflows.read"},
				{http.MethodPost, base + "/workflows/{workflow_id}/runs", "workflows.run"},
			} {
				var op operation
				if err := json.Unmarshal(spec.Paths[route.path][strings.ToLower(route.method)], &op); err != nil {
					t.Fatalf("%s %s missing or invalid: %v", route.method, route.path, err)
				}
				if op.Scope != route.scope || op.Responses["200"] == nil || op.Responses["401"] == nil || op.Responses["429"] == nil {
					t.Fatalf("%s %s scope or response contract changed", route.method, route.path)
				}
				if route.method == http.MethodPost && (len(op.Parameters) != 1 || op.Parameters[0].Name != "Idempotency-Key" || op.Parameters[0].In != "header" || !op.Parameters[0].Required) {
					t.Fatal("external workflow operation must declare the required Idempotency-Key header")
				}
				path := strings.NewReplacer("{community_id}", "fixture-community", "{workflow_id}", "fixture-workflow").Replace(route.path)
				unavailable := webTestResponse(t, server, route.method, path, "", "", http.StatusServiceUnavailable)
				var failure V1Response
				if err := json.Unmarshal(unavailable.Body.Bytes(), &failure); err != nil || failure.Code != "INTEGRATIONS_UNAVAILABLE" {
					t.Fatalf("%s %s did not reach the integration handler: %s", route.method, path, unavailable.Body)
				}
			}
		})
	}
}
