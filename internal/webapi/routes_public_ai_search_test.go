// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

func TestTelegramPublicAIRegistrationRequiresReachableCitations(t *testing.T) {
	for _, tt := range []struct {
		name, origin string
		withNews     bool
		want         bool
	}{
		{name: "unconfigured"},
		{name: "news without canonical origin", withNews: true},
		{name: "origin without source", origin: "https://wiki.example.com"},
		{name: "news with canonical origin", origin: "https://wiki.example.com", withNews: true, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := &Server{deps: Deps{Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nSAKURA_WIKI_PLATFORM_ORIGIN="+tt.origin+"\n")}, billingSvc: &billing.Service{}}
			if tt.withNews {
				server.deps.WikiReader = &wiki.PublicReader{}
			}
			runtime := &botingress.Runtime{}
			ConfigureHostedAssistantPublicAI(runtime, server)
			if runtime.AssistantPublicAIEnabled() != tt.want {
				t.Fatalf("unexpected Telegram AI search availability: %t", runtime.AssistantPublicAIEnabled())
			}
		})
	}
}

func TestPublicAISearchPlanningContract(t *testing.T) {
	const input = "找 @Sakura 提到的 \"流萤更新\"\n发行日期"
	prompt := publicAISearchPrompt(input)
	if !strings.HasSuffix(prompt, "\nUser query: "+strconv.Quote(input)) || strings.Contains(prompt, "\n发行日期") {
		t.Fatalf("provider prompt did not quote the user's text: %q", prompt)
	}
	if query, ok := parsePublicAISearchPlan(`{"query":"  @Sakura  "}`); !ok || query != "@Sakura" {
		t.Fatalf("valid plan produced %q, %t", query, ok)
	}
	for _, invalid := range []string{
		`{"query":"x","answer":"extra output"}`,
		`{"query":"x"} {"query":"later"}`,
		`{"query":"two\nlines"}`,
		`{"query":" "}`,
		`{"query":` + strconv.Quote(strings.Repeat("索", publicAISearchMaxQuery+1)) + `}`,
	} {
		if _, ok := parsePublicAISearchPlan(invalid); ok {
			t.Errorf("accepted invalid public search plan %q", invalid)
		}
	}
	server := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), ControlPlane: true, Logger: webTestLogger()})
	_, pattern := server.routes().Handler(httptest.NewRequest(http.MethodPost, publicAISearchPath, nil))
	if pattern != "POST "+publicAISearchPath {
		t.Fatalf("public AI search is mounted as %q", pattern)
	}
	webTestResponse(t, server, http.MethodPost, publicAISearchPath, `{"query":"fixture"}`, "", http.StatusUnauthorized)
}
