// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package wiki

import "testing"

func TestConsoleOIDCFlowMySQL(t *testing.T) {
	store := isolatedWikiStore(t)
	if err := store.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	service := NewAccountService(store)
	cfg := LoginConfig{ClientID: "123456", Origin: "https://console.example.test"}
	intent := ConsoleLoginIntent{LinkSessionID: "0123456789abcdef0123456789abcdef"}
	state, nonce, verifier, browser, err := service.BeginConsoleLogin(t.Context(), "", cfg, intent)
	if err != nil {
		t.Fatal(err)
	}
	otherBrowser, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := service.ConsumeLoginFlow(t.Context(), state, otherBrowser, cfg); err != nil || got != nil {
		t.Fatalf("unexpected browser: %+v %v", got, err)
	}
	got, err := service.ConsumeLoginFlow(t.Context(), state, browser, cfg)
	if err != nil || got == nil || got.Console == nil || *got.Console != intent || got.Nonce != nonce || got.Verifier != verifier || got.RedirectPath != "" {
		t.Fatalf("console purpose: %+v %v", got, err)
	}
	if got, err := service.ConsumeLoginFlow(t.Context(), state, browser, cfg); err != nil || got != nil {
		t.Fatalf("flow was reusable: %+v %v", got, err)
	}
	state, _, _, browser, err = service.BeginLogin(t.Context(), browser, `console:{"invite":"EXAMPLE"}`, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	got, err = service.ConsumeLoginFlow(t.Context(), state, browser, cfg)
	if err != nil || got == nil || got.Console != nil || got.RedirectPath != "/wiki" {
		t.Fatalf("reader flow purpose: %+v %v", got, err)
	}
}
