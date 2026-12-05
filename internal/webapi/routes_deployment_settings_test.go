// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/runtimeconfig"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type deploymentFixture struct {
	cfg          *config.Config
	store        *runtimeconfig.Document
	merchant     *runtimeconfig.Document
	envPath      string
	fileContents string
}

func newDeploymentSettingsFixture(t *testing.T, legacy string) deploymentFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	contents := "# startup\r\nSAKURA_DEPLOY_MODE=saas\r\nSAKURA_IN_PLACE=true\r\nSAKURA_MASTER_KEK=" + strings.Repeat("ae", 32) + "\r\n" + legacy
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = raw.Close() })
	for _, ddl := range []string{
		`CREATE TABLE tenants (id TEXT PRIMARY KEY)`,
		`CREATE TABLE tenant_configs (tenant_id TEXT,namespace TEXT,version INTEGER,payload TEXT,updated_by TEXT,created_at TEXT,updated_at TEXT,PRIMARY KEY(tenant_id,namespace))`,
		`CREATE TABLE runtime_config_history (tenant_id TEXT,namespace TEXT,version INTEGER,payload TEXT,changed_at TEXT,PRIMARY KEY(tenant_id,namespace,version))`,
	} {
		if _, err := raw.ExecContext(t.Context(), ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.ExecContext(t.Context(), "INSERT INTO tenants (id) VALUES (?)", tenant.DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	base := config.New(path, filepath.Join(filepath.Dir(path), "config.json"))
	keys, err := runtimeconfig.KeyRing(base, true)
	if err != nil {
		t.Fatal(err)
	}
	scoped := database.NewScopedDB(raw)
	f := deploymentFixture{
		store:    runtimeconfig.NewDeploymentEnvironment(scoped, keys, database.DialectSQLite),
		merchant: runtimeconfig.NewMerchantEnvironment(scoped, keys, database.DialectSQLite),
		envPath:  path, fileContents: contents,
	}
	f.cfg = f.reboot(t)
	return f
}

func (f deploymentFixture) reboot(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.New(f.envPath, filepath.Join(filepath.Dir(f.envPath), "config.json"))
	detach, err := cfg.AttachDeploymentEnvironment(t.Context(), f.store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach)
	return cfg
}

func TestDeploymentSettingsOwnerMigratesAndActivatesApprovedVersion(t *testing.T) {
	const legacy = "LLM_API_KEY=fixture-only-secret\r\nLLM_MODEL=legacy-model\r\nEMBEDDING_DIMENSION=1536\r\n" +
		"SAKURA_CHANNEL_INDEX_URL=https://search.example\r\nSAKURA_CHANNEL_INDEX_PREFIX=sakura-channel-v1\r\nSAKURA_CHANNEL_INDEX_PASSWORD=index-fixture-only-password\r\n"
	f := newDeploymentSettingsFixture(t, legacy)
	if f.cfg.EmbeddingDimension() != 1536 {
		t.Fatal("legacy dimension missing")
	}
	plan, err := f.cfg.MigrateDeploymentEnvironmentFile(t.Context(), "check")
	if err != nil || len(plan.Keys) != 6 {
		t.Fatalf("unexpected migration plan %v %v", plan, err)
	}
	if _, err := f.cfg.MigrateDeploymentEnvironmentFile(t.Context(), strings.Repeat("0", 64)); err == nil {
		t.Fatal("migration accepted a different file digest")
	}
	plan, err = f.cfg.MigrateDeploymentEnvironmentFile(t.Context(), plan.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(plan.Backup)
	if err != nil || string(backup) != f.fileContents {
		t.Fatal("original environment was not backed up")
	}
	trimmed, err := os.ReadFile(f.envPath)
	if err != nil || string(trimmed) != strings.TrimSuffix(f.fileContents, legacy) {
		t.Fatal("bootstrap lines were changed")
	}
	restarts := 0
	server := Server{deps: Deps{Config: f.reboot(t), TriggerRestart: func(reason string) {
		if reason != config.ApplyDeploymentEnvironment {
			t.Fatalf("unexpected reload reason %q", reason)
		}
		restarts++
	}}}
	call := func(method, path, body string, owner bool, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(ContextWithUser(req.Context(), WebUIUser{IsPlatformOwner: owner}))
		w := httptest.NewRecorder()
		server.handleDeploymentSettings(w, req)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d (%s)", method, path, w.Code, status, w.Body.String())
		}
		return w.Body.String()
	}
	call(http.MethodGet, deploymentSettingsPath, "", false, http.StatusForbidden)
	initial := call(http.MethodGet, deploymentSettingsPath, "", true, http.StatusOK)
	if strings.Contains(initial, "fixture-only-secret") || !strings.Contains(initial, "legacy-model") || server.deps.Config.Env.Get(config.KeyLLMAPIKey) != "fixture-only-secret" {
		t.Fatal("initial settings lost the API key or exposed its value")
	}
	if strings.Contains(initial, "index-fixture-only-password") || !strings.Contains(initial, "sakura-channel-v1") ||
		server.deps.Config.Env.Get(config.KeyChannelIndexPassword) != "index-fixture-only-password" {
		t.Fatal("channel index credentials were lost or exposed")
	}
	call(http.MethodPut, deploymentSettingsPath, `{"version":1,"changes":{"MYSQL_HOST":"elsewhere"}}`, true, http.StatusBadRequest)
	call(http.MethodPut, deploymentSettingsPath, `{"version":1,"changes":{"LLM_MODEL":"approved-model"}}`, true, http.StatusOK)
	call(http.MethodPut, deploymentSettingsPath, `{"version":1,"changes":{"LLM_MODEL":"stale"}}`, true, http.StatusConflict)
	if f.reboot(t).Env.Get(config.KeyLLMModel) != "legacy-model" || restarts != 0 {
		t.Fatal("draft applied while another role booted")
	}
	call(http.MethodPost, deploymentSettingsPath+"/apply", `{"version":2}`, true, http.StatusAccepted)
	call(http.MethodPut, deploymentSettingsPath, `{"version":3,"changes":{"LLM_MODEL":"next-draft"}}`, true, http.StatusOK)
	if f.reboot(t).Env.Get(config.KeyLLMModel) != "approved-model" || f.reboot(t).EmbeddingDimension() != 1536 || restarts != 1 {
		t.Fatal("service roles did not receive the approved version after reboot")
	}
}

func TestMerchantSettingsOwnerMaskingAndScope(t *testing.T) {
	f := newDeploymentSettingsFixture(t, "PADDLE_API_KEY=merchant-fixture-only\r\nPADDLE_ENVIRONMENT=live\r\nREPORT_ADMIN_IDS=1\r\n")
	detach, err := f.cfg.AttachMerchantEnvironment(t.Context(), f.merchant)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(detach)
	s := Server{deps: Deps{Config: f.cfg}}
	call := func(method, scope, body string, owner bool, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, deploymentSettingsPath+scope, strings.NewReader(body))
		r = r.WithContext(ContextWithUser(r.Context(), WebUIUser{IsPlatformOwner: owner}))
		w := httptest.NewRecorder()
		s.handleDeploymentSettings(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "merchant-fixture-only") {
			t.Fatalf("unexpected response or cache policy for %s scope %q (status %d)", method, scope, w.Code)
		}
		return w.Body.String()
	}
	const merchant = "?scope=merchant"
	call(http.MethodGet, merchant, "", false, http.StatusForbidden)
	initial := call(http.MethodGet, merchant, "", true, http.StatusOK)
	if !strings.Contains(initial, "PADDLE_API_KEY") || strings.Contains(initial, "REPORT_ADMIN_IDS") {
		t.Fatal("merchant settings returned the wrong field catalog")
	}
	if general := call(http.MethodGet, "", "", true, http.StatusOK); strings.Contains(general, "PADDLE_API_KEY") {
		t.Fatal("general settings returned merchant fields")
	}
	call(http.MethodPut, merchant, `{"version":1,"changes":{"REPORT_ADMIN_IDS":"2"}}`, true, http.StatusBadRequest)
	call(http.MethodPut, merchant, `{"version":1,"changes":{"PADDLE_ENVIRONMENT":"sandbox"}}`, true, http.StatusOK)
	call(http.MethodPut, "", `{"version":1,"changes":{"REPORT_ADMIN_IDS":"2"}}`, true, http.StatusOK)
	if f.cfg.Env.Get("PADDLE_ENVIRONMENT") == "sandbox" {
		t.Fatal("merchant draft was applied without activation and restart")
	}
	const support = "Contact billing about an existing purchase"
	call(http.MethodPut, merchant, `{"version":2,"changes":{"PADDLE_ENVIRONMENT":"live","TELEGRAM_STARS_SUPPORT_TEXT":"`+support+`"}}`, true, http.StatusOK)
	var restart string
	s.deps.TriggerRestart = func(reason string) { restart = reason }
	call(http.MethodPost, merchant, `{"version":3}`, true, http.StatusAccepted)
	if restart != config.ApplyDeploymentEnvironment {
		t.Fatalf("merchant activation did not request the configuration restart: %q", restart)
	}
	detach()
	reloaded, err := f.cfg.AttachMerchantEnvironment(t.Context(), f.merchant)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reloaded)
	if f.cfg.Env.Get("TELEGRAM_STARS_SUPPORT_TEXT") != support || f.cfg.Env.Get("TELEGRAM_STARS_PLAN_PRICES") != "" {
		t.Fatal("Stars support-only settings were not restored after restart")
	}
}
