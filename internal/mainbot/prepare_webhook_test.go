// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestOriginalReceiverInfoRequiresCompleteTelegramState(t *testing.T) {
	for _, test := range []struct {
		name, result string
		ok           bool
	}{
		{"empty receiver", `{"url":"","pending_update_count":0}`, true},
		{"pending receipt", `{"url":"","pending_update_count":378}`, true},
		{"unknown receiver", `{"pending_update_count":0}`, false},
		{"unknown backlog", `{"url":""}`, false},
		{"invalid backlog", `{"url":"","pending_update_count":-1}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/bot139:fixture/getWebhookInfo" {
					t.Error("unexpected Telegram operation")
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"ok":true,"result":%s}`, test.result)
			}))
			defer server.Close()
			api := tg.NewDirectBotAPI(tg.WithDirectBaseURL(server.URL))
			_, err := originalReceiverInfo(t.Context(), api, "139:fixture")
			if (err == nil) != test.ok {
				t.Fatalf("unexpected receiver validation: %v", err)
			}
		})
	}
}
