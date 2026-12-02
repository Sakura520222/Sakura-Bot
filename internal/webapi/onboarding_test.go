// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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
		missing                     []string
	}{
		{"bot removed", "left", "creator", tenantstore.ErrBotNotReady, nil},
		{"admin demoted", "administrator", "member", tenantstore.ErrNotChatAdmin, nil},
		{"read-only bot", "administrator", "creator", nil, []string{"post_messages", "edit_messages", "delete_messages"}},
		{"creator can bind and request takeover", "administrator", "creator", nil, nil},
		{"administrator can bind without takeover authority", "administrator", "administrator", nil, nil},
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
						"can_post_messages": tc.missing == nil, "can_edit_messages": tc.missing == nil, "can_delete_messages": tc.missing == nil,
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
			if tc.missing != nil {
				var missing *botRightsRequired
				if !errors.As(err, &missing) || !missing.channel || !slices.Equal(missing.rights, tc.missing) {
					t.Fatalf("expected precise missing rights, got %+v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("VerifyChat err=%v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && chat != (tenantstore.VerifiedChat{Type: tenant.ChatTypeChannel, Title: "Live Title", Username: "live_channel", Creator: tc.userStatus == "creator"}) {
				t.Fatalf("unexpected chat metadata %+v", chat)
			}
		})
	}
}

func TestManagedChatPermissionsAndCancellation(t *testing.T) {
	srv := openP1WrapupServer(t, "", nil, nil)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChatID int64 `json:"chat_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ChatID != -1002345761655 {
			t.Errorf("permissions did not target the bound channel: %+v, %v", body, err)
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"status":"administrator","user":{"id":123456},"can_manage_chat":true}}`))
	}))
	t.Cleanup(upstream.Close)
	srv.deps.DirectBotAPI = tg.NewDirectBotAPI(tg.WithDirectBaseURL(upstream.URL))
	cookies := saasOwnerCookies(t, srv, "123456:test-token")
	ctx := tenant.WithContext(t.Context(), tenant.DefaultSelfHostedContext("admin", "zh-CN"))
	chat, err := srv.tenantRepo.BindManagedChat(ctx, tenant.DefaultCommunityID, -1002345761655, tenant.ChatTypeChannel, "Test Channel", "PreviewChannel")
	if err != nil {
		t.Fatal(err)
	}
	if err = srv.deps.Config.UpdateConfig(func(doc map[string]any) error {
		doc["channels"] = []string{"https://t.me/c/2345761655"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	request := func(method, path string, authenticated bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if authenticated {
			for _, cookie := range cookies {
				req.AddCookie(cookie)
			}
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	path := "/api/v1/communities/" + tenant.DefaultCommunityID + "/managed-chats/" + chat.ID
	if rec := request(http.MethodGet, path+"/permissions", true); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), "admin=post_messages+edit_messages+delete_messages") {
		t.Fatalf("permission diagnostic: %d %s", rec.Code, rec.Body.String())
	}
	if rec := request(http.MethodGet, "/api/channels", true); rec.Code != 200 ||
		!strings.Contains(strings.ToLower(rec.Body.String()), `"username":"previewchannel"`) {
		t.Fatalf("monitored ID should expose bound Telegram username: %d %s", rec.Code, rec.Body.String())
	}
	if rec := request(http.MethodDelete, path, false); rec.Code != 401 {
		t.Fatalf("unauthenticated cancellation: %d", rec.Code)
	}
	wrong := strings.Replace(path, tenant.DefaultCommunityID, "other-community", 1)
	if rec := request(http.MethodDelete, wrong, true); rec.Code != 404 {
		t.Fatalf("cross-community cancellation: %d %s", rec.Code, rec.Body.String())
	}
	if rec := request(http.MethodDelete, path, true); rec.Code != 200 {
		t.Fatalf("owner cancellation: %d %s", rec.Code, rec.Body.String())
	}
	if rec := request(http.MethodGet, path+"/permissions", true); rec.Code != 404 {
		t.Fatalf("canceled asset still accessible: %d %s", rec.Code, rec.Body.String())
	}
	if got := srv.deps.Config.Channels(); !slices.Equal(got, []string{"https://t.me/c/2345761655"}) {
		t.Fatalf("standalone monitoring was modified: %v", got)
	}
}
