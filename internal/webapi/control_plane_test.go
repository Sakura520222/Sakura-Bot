// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestControlPlaneExposesTenantAPIWithDatabaseSessions(t *testing.T) {
	// An all-in-one deployment can migrate a legacy login. On a dedicated SaaS
	// controller, only the database session and explicitly mounted routes apply.
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nTELEGRAM_BOT_TOKEN=123:fake\nWEBUI_DEV_MODE=true\n")
	s := New(Deps{Config: cfg, ControlPlane: true})
	legacy, err := CreateAccessToken("admin", s.sessionSigningKey(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"/api/v1/admin/overview", "/api/v1/billing/overview"} {
		req := httptest.NewRequest("GET", url, nil)
		req.Header.Set("Authorization", "Bearer "+legacy)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d", url, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/auth/session", nil))
	var status struct {
		Data struct {
			Legacy bool `json:"legacy_token_auth"`
			Dev    bool `json:"dev_mode"`
		}
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &status) != nil || status.Data.Legacy || status.Data.Dev {
		t.Fatalf("session: %d %s", rec.Code, rec.Body)
	}
	req := httptest.NewRequest("POST", "/api/v1/auth/login", strings.NewReader(`{"token":"dev"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("legacy login: %d", rec.Code)
	}
	req = httptest.NewRequest("GET", "/api/health", nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var health struct {
		Status string `json:"status"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &health) != nil || health.Status != "ok" {
		t.Fatalf("legacy health: %d %s", rec.Code, rec.Body)
	}
}
