// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
)

func TestHostedUserBotSettingsOwnerCanApplyOneDeploymentFlag(t *testing.T) {
	dir := t.TempDir()
	env, json := filepath.Join(dir, ".env"), filepath.Join(dir, "config.json")
	const original = "# keep\r\nSAKURA_DEPLOY_MODE=saas\r\nSAKURA_IN_PLACE=true\r\nTELEGRAM_API_ID=1\r\nTELEGRAM_API_HASH=fixture\r\nSAKURA_MASTER_KEK=v1:synthetic-userbot-setting-fixture\r\n"
	if err := os.WriteFile(env, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	var restarts []string
	s := Server{deps: Deps{Config: config.New(env, json), TriggerRestart: func(reason string) { restarts = append(restarts, reason) }}}
	request := func(method, input string, owner bool, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, hostedUserBotSettingsPath, strings.NewReader(input))
		r = r.WithContext(ContextWithUser(r.Context(), WebUIUser{UserID: "actor", IsPlatformOwner: owner}))
		w := httptest.NewRecorder()
		s.handleHostedUserBotSettings(w, r)
		if w.Code != status {
			t.Fatalf("status %d, want %d, body %s", w.Code, status, w.Body.String())
		}
		return w.Body.String()
	}
	request(http.MethodPut, `{"enabled":true}`, false, http.StatusForbidden)
	request(http.MethodPut, `{"enabled":false,"path":"ignored"}`, true, http.StatusBadRequest)
	if body := request(http.MethodGet, "", true, http.StatusOK); !strings.Contains(body, `"editable":true,"enabled":false,"running":false`) {
		t.Fatalf("unexpected initial settings: %s", body)
	}
	request(http.MethodPut, `{"enabled":true}`, true, http.StatusOK)
	if len(restarts) != 1 || restarts[0] != "hosted_userbots_setting" || !s.deps.Config.HostedUserBotsEnabled() || !config.New(env, json).HostedUserBotsEnabled() {
		t.Fatal("flag did not reach both boot paths")
	}
	request(http.MethodPut, `{"enabled":false}`, true, http.StatusOK)
	data, err := os.ReadFile(env)
	if err != nil || string(data) != original+"SAKURA_HOSTED_USERBOTS=false\r\n" || s.deps.Config.HostedUserBotsEnabled() {
		t.Fatal("other deployment settings changed")
	}
}
