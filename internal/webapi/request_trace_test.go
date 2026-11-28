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

	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestAccessLogTraceUsesAuthenticatedScope(t *testing.T) {
	opts := logging.DefaultMainOptions()
	opts.BaseLogFilePath = filepath.Join(t.TempDir(), "web.log")
	opts.LogToConsole = false
	logger, handler, path, err := logging.SetupMain(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	s := New(Deps{Config: webTestConfig(t), Logger: logger})
	bearer := webTestAdmin(t, s)
	const forged = "caller-chosen-trace"
	const query = "sensitive-query-canary"
	do := func(token string, status int) (string, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/current?ticket="+query, nil)
		req.Header.Set(requestIDHeader, forged)
		req.Header.Set("X-Tenant-ID", "forged-tenant")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		var response struct {
			RequestID string `json:"request_id"`
			Data      struct {
				ActorID string `json:"actor_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if w.Code != status || len(response.RequestID) != 32 || response.RequestID != w.Header().Get(requestIDHeader) {
			t.Fatalf("response trace/status mismatch: %d %s", w.Code, w.Body)
		}
		return response.RequestID, response.Data.ActorID
	}
	tid, actor := do(bearer, http.StatusOK)
	unauthorized, _ := do("", http.StatusUnauthorized)
	if tid == unauthorized || actor == "" {
		t.Fatal("request traces or authenticated actor were missing")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(content)
	for _, bad := range []string{forged, query, bearer, "forged-tenant"} {
		if strings.Contains(text, bad) {
			t.Fatalf("caller-controlled value written to access log: %q", text)
		}
	}
	for _, want := range []string{
		"tenant_id=" + tenant.DefaultTenantID + " community_id=" + tenant.DefaultCommunityID + " actor_id=" + actor + " trace_id=" + tid,
		`tenant_id="" community_id="" actor_id="" trace_id=` + unauthorized,
		`route="GET /api/v1/tenants/current"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
}
