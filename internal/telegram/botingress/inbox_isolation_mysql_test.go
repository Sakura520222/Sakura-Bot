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
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLMainInboxIsolatesBusyTenant(t *testing.T) {
	for _, account := range []string{"main", "main-native"} {
		t.Run(account, func(t *testing.T) { exerciseMainInboxIsolatesBusyTenant(t, account) })
	}
}

func exerciseMainInboxIsolatesBusyTenant(t *testing.T, account string) {
	withMySQLIngress(t, func(t *testing.T, db *sql.DB, dialect database.Dialect) {
		const quietGroup int64 = -1001234567001
		const quietUser int64 = 701
		const quietModerator int64 = 702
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
				if payload.User == 99 || payload.Chat == quietGroup && payload.User == quietModerator {
					status = "administrator"
				} else if account == "main-native" && payload.Chat == quietGroup && payload.User == quietUser {
					status = "kicked"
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
				if json.NewDecoder(req.Body).Decode(&payload) != nil {
					t.Error("unexpected interactive reply")
					return
				}
				switch {
				case payload.Chat == quietUser:
					quietEffects <- "private reply"
				case account == "main-native" && payload.Chat == quietGroup:
					quietEffects <- "guard review"
				default:
					t.Errorf("unexpected interactive destination: %d", payload.Chat)
					return
				}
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
		newRuntime := NewMain
		if account == "main-native" {
			newRuntime = NewNativeMain
		}
		r, err := newRuntime(cfg, database.NewPlatformDB(db), dialect, tg.NewDirectBotAPI(tg.WithDirectBaseURL(upstream.URL)), nil)
		if err != nil || r == nil || r.account != account || (r.Handler == nil) != (account == "main-native") {
			t.Fatalf("initialize %s transport: %v", account, err)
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
		bindGuard := func(scope context.Context, community string, chatID int64) *tenant.ManagedChat {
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
			return asset
		}
		busyChats := []int64{-1001234567011, -1001234567012, -1001234567013, -1001234567014, -1001234567015}
		var firstBusyAsset *tenant.ManagedChat
		for _, chat := range busyChats {
			asset := bindGuard(busy, busyCommunity, chat)
			if chat == busyChats[0] {
				firstBusyAsset = asset
			}
		}
		quietAsset := bindGuard(quiet, quietCommunity, quietGroup)
		interactive := "/start " + managedguard.ManagedAppealStartPrefix + quietAsset.ID
		mux := http.NewServeMux()
		if r.Handler != nil {
			mux.Handle("POST /webhooks/telegram/bot/{account_id}", r.Handler)
			challenge, err := r.onboarding.CreateBindChallenge(quiet, quietCommunity, r.botID, "FixtureBot")
			if err != nil {
				t.Fatal(err)
			}
			interactive = "/start bind_" + challenge.Token
		}
		enqueue := func(id int, chatID, user int64, chatType, message string) {
			t.Helper()
			date := time.Now().Add(2 * time.Second)
			if account == "main-native" {
				err := r.NativeMessage(ctx, &mtproto.IncomingMessage{
					ID: id, ChatID: chatID, SenderID: user, Text: message, Date: date,
					IsPrivate: chatType == "private", IsSupergroup: chatType == "supergroup",
				}, false, false)
				if err != nil {
					t.Fatalf("enqueue native %d: %v", id, err)
				}
				return
			}
			body := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":%d,"chat":{"type":%q,"id":%d},"from":{"id":%d},"text":%q}}`,
				id, id, date.Unix(), chatType, chatID, user, message)
			req := httptest.NewRequest("POST", "/webhooks/telegram/bot/main", strings.NewReader(body)).WithContext(ctx)
			req.Header.Set(botapi.HeaderSecretToken, "inbox-isolation")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("enqueue %d: HTTP %d", id, w.Code)
			}
		}

		otherAccount := "main-native"
		if account == otherAccount {
			otherAccount = "main"
		}
		busyTenant, _ := tenant.RequireTenantID(busy)
		if err := r.enqueueTask(ctx, otherAccount, 1, "picker", busyTenant, task{User: quietUser}); err != nil {
			t.Fatal(err)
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
		// Use a durable inbox record for the later same-group item. The guard
		// intake for that group is fenced by its pending delete transaction.
		if err := r.enqueueTask(ctx, account, 1000, "guard", busyTenant, task{
			Asset: firstBusyAsset.ID, Community: busyCommunity, ChatID: busyChats[0], MessageID: 5,
		}); err != nil {
			t.Fatal(err)
		}
		enqueue(6, busyChats[4], 33, "supergroup", "more spam")
		enqueue(7, quietGroup, 34, "supergroup", "spam in another tenant")
		enqueue(8, quietUser, quietUser, "private", interactive)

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
				t.Fatalf("other tenant's moderation and private reply must run while the busy tenant is blocked, observed %v", observed)
			}
		}
		var foreignStatus string
		if err := db.QueryRowContext(ctx, `SELECT status FROM telegram_webhook_inbox
			WHERE account_id=? AND bot_id=? AND update_id=1`, otherAccount, r.botID).Scan(&foreignStatus); err != nil || foreignStatus != "pending" {
			t.Fatalf("other transport's receipt was consumed: %q %v", foreignStatus, err)
		}
		var waiting int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM telegram_webhook_inbox
			WHERE account_id=? AND bot_id=? AND tenant_id=? AND kind='guard' AND status='pending'`, account, r.botID, busyTenant).Scan(&waiting); err != nil || waiting != 2 {
			t.Fatalf("busy tenant should retain its same-group reply and fifth group: %d %v", waiting, err)
		}
		if account == "main-native" {
			if err := r.NativeMessage(ctx, &mtproto.IncomingMessage{
				ID: 9, ChatID: quietGroup, SenderID: quietModerator, Text: "/guard_review",
				Date: time.Now().Add(2 * time.Second), IsSupergroup: true, ReplyToMsgID: 7,
			}, false, false); err != nil {
				t.Fatal(err)
			}
			select {
			case effect := <-quietEffects:
				if effect != "guard review" {
					t.Fatalf("native review did not use the interactive reply path: %s", effect)
				}
			case <-ctx.Done():
				t.Fatal("native guard review did not reach Telegram")
			}
			var reviewed bool
			if err := db.QueryRowContext(ctx, `SELECT reviewed FROM managed_guard_cases
				WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND message_id=7`,
				quietAsset.TenantID, quietAsset.CommunityID, quietAsset.ID).Scan(&reviewed); err != nil || !reviewed {
				t.Fatalf("native command did not review its scoped case: %v %v", reviewed, err)
			}
		}
	})
}
