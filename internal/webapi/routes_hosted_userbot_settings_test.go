// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
)

func TestHostedUserBotSettingsOwnerCanApplyOneDeploymentFlag(t *testing.T) {
	const original = "TELEGRAM_API_ID=1\r\nTELEGRAM_API_HASH=fixture\r\n"
	fixture := newDeploymentSettingsFixture(t, original)
	var restarts []string
	s := Server{deps: Deps{Config: fixture.cfg, TriggerRestart: func(reason string) { restarts = append(restarts, reason) }}}
	mux := http.NewServeMux()
	s.registerV1Routes(mux)
	request := func(method, input string, owner bool, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, hostedUserBotSettingsPath, strings.NewReader(input))
		r = r.WithContext(ContextWithUser(r.Context(), WebUIUser{UserID: "actor", IsPlatformOwner: owner}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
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
	request(http.MethodHead, `{"enabled":true}`, true, http.StatusOK)
	if len(restarts) != 0 || fixture.reboot(t).HostedUserBotsEnabled() {
		t.Fatal("HEAD changed the deployment flag or triggered a restart")
	}
	request(http.MethodPut, `{"enabled":true}`, true, http.StatusOK)
	if len(restarts) != 1 || restarts[0] != config.ApplyDeploymentEnvironment || !fixture.reboot(t).HostedUserBotsEnabled() {
		t.Fatal("flag was not committed for the next service group")
	}
	s.deps.Config = fixture.reboot(t)
	request(http.MethodPut, `{"enabled":false}`, true, http.StatusOK)
	data, err := os.ReadFile(fixture.envPath)
	if err != nil || string(data) != fixture.fileContents || fixture.reboot(t).HostedUserBotsEnabled() {
		t.Fatal("database toggle changed the bootstrap file or the next generation still has hosted UserBots enabled")
	}
}
