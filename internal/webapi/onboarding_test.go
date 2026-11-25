// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestDirectBotBindVerifierChecksCurrentRightsAndMetadata(t *testing.T) {
	const chatID = -1001125107539
	const botID = 123456
	const userID = 767676
	for _, tc := range []struct {
		name, botStatus, userStatus string
		wantErr                     error
	}{
		{"bot removed", "left", "creator", tenantstore.ErrBotNotReady},
		{"admin demoted", "administrator", "member", tenantstore.ErrNotChatAdmin},
		{"can bind", "administrator", "creator", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ChatID int64 `json:"chat_id"`
					UserID int64 `json:"user_id"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChatID != chatID {
					t.Errorf("getChat/GetChatMember did not use receipt chat ID: %+v err=%v", req, err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/bot123456:fixture/getChatMember":
					status := tc.botStatus
					if req.UserID == userID {
						status = tc.userStatus
					} else if req.UserID != botID {
						t.Errorf("unexpected user ID %d", req.UserID)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{
						"status": status, "user": map[string]any{"id": req.UserID}, "can_manage_chat": true,
					}})
				case "/bot123456:fixture/getChat":
					_, _ = w.Write([]byte(`{"ok":true,"result":{"id":-1001125107539,"type":"channel","title":"Live Title","username":"live_channel"}}`))
				default:
					t.Errorf("unexpected Telegram API call %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(upstream.Close)
			v := directBotBindVerifier{
				api: tg.NewDirectBotAPI(tg.WithDirectBaseURL(upstream.URL)), token: "123456:fixture", botID: botID,
			}
			chat, err := v.VerifyChat(t.Context(), chatID, userID)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("VerifyChat err=%v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && chat != (tenantstore.VerifiedChat{Type: tenant.ChatTypeChannel, Title: "Live Title", Username: "live_channel"}) {
				t.Fatalf("unexpected chat metadata %+v", chat)
			}
		})
	}
}
