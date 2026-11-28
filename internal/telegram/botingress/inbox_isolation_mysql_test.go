// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLMainInboxIsolatesBusyTenant(t *testing.T) {
	withMySQLIngress(t, func(t *testing.T, db *sql.DB, dialect database.Dialect) {
		const quietGroup int64 = -1001234567001
		const quietUser int64 = 701
		busyEntered := make(chan int64, 5)
		busyEnded := make(chan int64, 5)
		quietEffects := make(chan string, 2)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var payload struct {
				Chat int64 `json:"chat_id"`
				User int64 `json:"user_id"`
			}
			switch req.URL.Path {
			case "/bot99:isolation/getMe":
				fmt.Fprint(w, `{"ok":true,"result":{"id":99,"is_bot":true,"username":"FixtureBot"}}`)
			case "/bot99:isolation/getChatMember":
				if json.NewDecoder(req.Body).Decode(&payload) != nil {
					t.Error("invalid membership check")
					return
				}
				status := "member"
				if payload.User == 99 {
					status = "administrator"
				}
				fmt.Fprintf(w, `{"ok":true,"result":{"user":{"id":%d,"is_bot":%t},"status":%q,"can_delete_messages":true}}`, payload.User, payload.User == 99, status)
			case "/bot99:isolation/deleteMessage":
				if json.NewDecoder(req.Body).Decode(&payload) != nil {
					t.Error("invalid moderation request")
					return
				}
				if payload.Chat != quietGroup {
					busyEntered <- payload.Chat
					<-req.Context().Done()
					busyEnded <- payload.Chat
					return
				}
				quietEffects <- "moderation"
				fmt.Fprint(w, `{"ok":true,"result":true}`)
			case "/bot99:isolation/sendMessage":
				if json.NewDecoder(req.Body).Decode(&payload) != nil || payload.Chat != quietUser {
					t.Error("unexpected interactive reply")
					return
				}
				quietEffects <- "binding reply"
				fmt.Fprint(w, `{"ok":true,"result":{"message_id":8}}`)
			default:
				t.Errorf("unexpected Telegram method: %s", req.URL.Path)
				http.NotFound(w, req)
			}
		}))
		defer upstream.Close()

		dir := t.TempDir()
		env := filepath.Join(dir, ".env")
		if err := os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=99:isolation\nTELEGRAM_WEBHOOK_SECRET=inbox-isolation\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := config.New(env, filepath.Join(dir, "config.json"))
		r, err := NewMain(cfg, database.NewPlatformDB(db), dialect, tg.NewDirectBotAPI(tg.WithDirectBaseURL(upstream.URL)), nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		newTenant := func(slug string) (context.Context, string) {
			t.Helper()
			tenantRecord, community, err := r.repo.CreateTenant(ctx, slug, slug, "en-US", "UTC")
			if err != nil {
				t.Fatal(err)
			}
			scope := tenant.Context{TenantID: tenantRecord.ID, CommunityID: community.ID, ActorID: database.NewUUIDv7Hex()}
			return tenant.WithContext(ctx, scope), community.ID
		}
		busy, busyCommunity := newTenant("inbox-busy")
		quiet, quietCommunity := newTenant("inbox-quiet")
		bindGuard := func(scope context.Context, community string, chatID int64) {
			t.Helper()
			asset, err := r.repo.BindManagedChat(scope, community, chatID, tenant.ChatTypeSupergroup, "guard fixture", "")
			if err != nil {
				t.Fatal(err)
			}
			policy := managedguard.Policy{Mode: "delete", Rules: []guard.GuardRule{
				{ID: "spam", Target: "message", Kind: "keyword", Value: "spam", Action: "delete"},
			}}
			if _, err = r.guard.Configure(scope, *asset, policy); err != nil {
				t.Fatal(err)
			}
		}
		busyChats := []int64{-1001234567011, -1001234567012, -1001234567013, -1001234567014, -1001234567015}
		for _, chat := range busyChats {
			bindGuard(busy, busyCommunity, chat)
		}
		bindGuard(quiet, quietCommunity, quietGroup)
		challenge, err := r.onboarding.CreateBindChallenge(quiet, quietCommunity, r.botID, "FixtureBot")
		if err != nil {
			t.Fatal(err)
		}

		mux := http.NewServeMux()
		mux.Handle("POST /webhooks/telegram/bot/{account_id}", r.Handler)
		enqueue := func(id int, chatID, user int64, chatType, message string) {
			t.Helper()
			body := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":%d,"chat":{"type":%q,"id":%d},"from":{"id":%d},"text":%q}}`,
				id, id, time.Now().Add(2*time.Second).Unix(), chatType, chatID, user, message)
			req := httptest.NewRequest("POST", "/webhooks/telegram/bot/main", strings.NewReader(body)).WithContext(ctx)
			req.Header.Set(botapi.HeaderSecretToken, "inbox-isolation")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("enqueue %d: HTTP %d", id, w.Code)
			}
		}

		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		defer func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		for i, chat := range busyChats[:4] {
			enqueue(i+1, chat, 33, "supergroup", "spam from the busy group")
			select {
			case started := <-busyEntered:
				if started != chat {
					t.Fatalf("expected busy group %d, got %d", chat, started)
				}
			case <-ctx.Done():
				t.Fatal("busy group did not reach Telegram moderation")
			}
		}
		enqueue(5, busyChats[4], 33, "supergroup", "more spam")
		enqueue(6, quietGroup, 34, "supergroup", "spam in another tenant")
		enqueue(7, quietUser, quietUser, "private", "/start bind_"+challenge.Token)

		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		observed := make(map[string]bool, 2)
		for len(observed) < 2 {
			select {
			case effect := <-quietEffects:
				observed[effect] = true
			case chat := <-busyEntered:
				t.Fatalf("busy tenant took a fifth slot for chat %d", chat)
			case chat := <-busyEnded:
				t.Fatalf("busy chat %d ended before isolation could be verified", chat)
			case <-deadline.C:
				t.Fatalf("other tenant's moderation and binding must run while the busy tenant is blocked, observed %v", observed)
			}
		}
	})
}
