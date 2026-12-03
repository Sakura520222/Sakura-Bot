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
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLMainInboxIsolatesBusyTenant(t *testing.T) {
	for _, account := range []string{"main", "main-native"} {
		t.Run(account, func(t *testing.T) { exerciseMainInboxIsolatesBusyTenant(t, account, false) })
	}
}

func TestMySQLMixedForwardingAndGuardIsolation(t *testing.T) {
	t.Run("main-native", func(t *testing.T) { exerciseMainInboxIsolatesBusyTenant(t, "main-native", true) })
	t.Run("main-webhook", func(t *testing.T) { exerciseMainInboxIsolatesBusyTenant(t, "main", true) })
}

func exerciseMainInboxIsolatesBusyTenant(t *testing.T, account string, mixedForwarding bool) {
	withMySQLIngress(t, func(t *testing.T, db *sql.DB, dialect database.Dialect) {
		const quietGroup int64 = -1001234567001
		const quietUser int64 = 701
		const quietModerator int64 = 702
		const lockedGroup int64 = -1001234567011
		const busySource int64 = -1001234567091
		const busyTarget int64 = -1001234567092
		const busyMessage = 61
		const deliveredMessage = 1061
		const webhookPath = "/webhooks/telegram/bot/main"
		const webhookURL = "https://console.example.test" + webhookPath
		const webhookSecret = "inbox-isolation"
		mainWebhook := mixedForwarding && account == "main"
		useAppeal := account == "main-native" || mainWebhook
		if account == "main" {
			db.SetMaxOpenConns(8)
		}
		botID := int64(99)
		var redisRuntime *Runtime
		if mixedForwarding && os.Getenv("SAKURA_TEST_REDIS_URL") != "" {
			redisRuntime, _ = redisSendRuntimes(t)
			botID = redisRuntime.botID
		}
		botPrefix := fmt.Sprintf("/bot%d:isolation", botID)
		busyEntered := make(chan int64, 5)
		busyEnded := make(chan int64, 5)
		releaseLockedGroup := make(chan struct{})
		quietEffects := make(chan string, 2)
		forwardingEntered := make(chan struct{}, 1)
		releaseForwarding := make(chan struct{})
		webhookRegistered := make(chan struct{}, 1)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var payload struct {
				Chat int64 `json:"chat_id"`
				User int64 `json:"user_id"`
				From int64 `json:"from_chat_id"`
				ID   int64 `json:"message_id"`
			}
			switch req.URL.Path {
			case botPrefix + "/setWebhook":
				var registration struct {
					URL    string `json:"url"`
					Secret string `json:"secret_token"`
					Drop   bool   `json:"drop_pending_updates"`
				}
				if !mainWebhook || json.NewDecoder(req.Body).Decode(&registration) != nil ||
					registration.URL != webhookURL || registration.Secret != webhookSecret || registration.Drop {
					t.Error("unexpected main Webhook registration")
					http.Error(w, "unexpected main Webhook registration", http.StatusBadRequest)
					return
				}
				fmt.Fprint(w, `{"ok":true,"result":true}`)
				select {
				case webhookRegistered <- struct{}{}:
				default:
				}
			case botPrefix + "/getMe":
				fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"is_bot":true,"username":"FixtureBot"}}`, botID)
			case botPrefix + "/getChat":
				if json.NewDecoder(req.Body).Decode(&payload) != nil || (payload.Chat != busySource && payload.Chat != busyTarget) {
					t.Error("unexpected forwarding chat check")
					return
				}
				fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"type":"channel"}}`, payload.Chat)
			case botPrefix + "/getChatMember":
				if json.NewDecoder(req.Body).Decode(&payload) != nil {
					t.Error("invalid membership check")
					return
				}
				status := "member"
				if payload.User == botID || payload.Chat == quietGroup && payload.User == quietModerator {
					status = "administrator"
				} else if useAppeal && payload.Chat == quietGroup && payload.User == quietUser {
					status = "kicked"
				}
				fmt.Fprintf(w, `{"ok":true,"result":{"user":{"id":%d,"is_bot":%t},"status":%q,"can_delete_messages":true,"can_post_messages":true}}`, payload.User, payload.User == botID, status)
			case botPrefix + "/copyMessage":
				if json.NewDecoder(req.Body).Decode(&payload) != nil || payload.From != busySource || payload.Chat != busyTarget || payload.ID != busyMessage {
					t.Error("unexpected forwarding request")
					return
				}
				select {
				case forwardingEntered <- struct{}{}:
				default:
					t.Error("duplicate forwarding request")
					return
				}
				select {
				case <-releaseForwarding:
					fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, deliveredMessage)
				case <-req.Context().Done():
				}
			case botPrefix + "/deleteMessage":
				if json.NewDecoder(req.Body).Decode(&payload) != nil {
					t.Error("invalid moderation request")
					return
				}
				if payload.Chat != quietGroup {
					select {
					case busyEntered <- payload.Chat:
					case <-req.Context().Done():
						return
					}
					var release <-chan struct{}
					if payload.Chat == lockedGroup && payload.ID == 1 {
						release = releaseLockedGroup
					}
					select {
					case <-release:
						fmt.Fprint(w, `{"ok":true,"result":true}`)
					case <-req.Context().Done():
						select {
						case busyEnded <- payload.Chat:
						default:
						}
					}
					return
				}
				quietEffects <- "moderation"
				fmt.Fprint(w, `{"ok":true,"result":true}`)
			case botPrefix + "/sendMessage":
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
		settings := fmt.Sprintf("TELEGRAM_BOT_TOKEN=%d:isolation\nTELEGRAM_WEBHOOK_SECRET=%s\n", botID, webhookSecret)
		if mainWebhook {
			settings += "SAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nSAKURA_MAIN_TRANSPORT=webhook\nTELEGRAM_WEBHOOK_PUBLIC_URL=" + webhookURL + "\n"
		}
		if err := os.WriteFile(env, []byte(settings), 0600); err != nil {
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
		if redisRuntime != nil {
			r.UseRedis(redisRuntime.redisClient)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		mux := http.NewServeMux()
		if r.Handler != nil {
			mux.Handle("POST /webhooks/telegram/bot/{account_id}", r.Handler)
		}
		serveWebhook := func(call context.Context, body, secret string) *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(call, http.MethodPost, webhookPath, strings.NewReader(body))
			req.Header.Set(botapi.HeaderSecretToken, secret)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			return w
		}
		postWebhook := func(body, secret string, want int) {
			t.Helper()
			w := serveWebhook(ctx, body, secret)
			if w.Code != want {
				t.Fatalf("Webhook HTTP %d, want %d: %s", w.Code, want, w.Body)
			}
		}
		if mainWebhook {
			// Come up after cutover so this fixture tests the original receiver's
			// live Webhook route without taking over an actual Bot.
			if _, err := db.ExecContext(ctx, `INSERT INTO main_bot_transport(bot_id,mode,changed_ms) VALUES(?,'webhook',?)`, botID, time.Now().UnixMilli()); err != nil {
				t.Fatal(err)
			}
			r.UseOriginalQueue(originalwebhook.New(database.NewPlatformDB(db), botID, nil, originalwebhook.Policy{}))
		}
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
		var forwardRule distribution.Rule
		if mixedForwarding {
			source, err := r.repo.BindManagedChat(busy, busyCommunity, busySource, tenant.ChatTypeChannel, "forward source", "")
			if err != nil {
				t.Fatal(err)
			}
			target, err := r.repo.BindManagedChat(busy, busyCommunity, busyTarget, tenant.ChatTypeChannel, "forward target", "")
			if err != nil {
				t.Fatal(err)
			}
			forwardRule, err = r.distribution.Save(busy, busyCommunity, distribution.Rule{
				Source: source.ID, Target: target.ID, Mode: "copy", Delete: "keep", Enabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if mainWebhook {
				body := fmt.Sprintf(`{"update_id":%d,"channel_post":{"message_id":%d,"date":%d,"chat":{"type":"channel","id":%d},"text":"busy forwarding fixture"}}`,
					busyMessage, busyMessage, time.Now().Add(2*time.Second).Unix(), busySource)
				postWebhook(body, "wrong-secret", http.StatusUnauthorized)
				var rejected int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM original_main_updates WHERE bot_id=? AND update_id=?`, botID, busyMessage).Scan(&rejected); err != nil || rejected != 0 {
					t.Fatalf("bad Webhook secret left a durable receipt: %d %v", rejected, err)
				}
				postWebhook(body, webhookSecret, http.StatusOK)
				var pinned int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM original_main_updates WHERE bot_id=? AND update_id=?
					AND tenant_id=? AND asset_id=? AND status='ignored' AND body IS NULL`, botID, busyMessage, source.TenantID, source.ID).Scan(&pinned); err != nil || pinned != 1 {
					t.Fatalf("channel post did not pass through the original main Webhook receipt: %d %v", pinned, err)
				}
			} else if err := r.NativeMessage(ctx, &mtproto.IncomingMessage{
				ID: busyMessage, ChatID: busySource, Text: "busy forwarding fixture", Date: time.Now().Add(2 * time.Second), IsBroadcast: true,
			}, false, false); err != nil {
				t.Fatal(err)
			}
		}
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
		busyChats := []int64{lockedGroup, -1001234567012, -1001234567013, -1001234567014, -1001234567015}
		var firstBusyAsset *tenant.ManagedChat
		for _, chat := range busyChats {
			asset := bindGuard(busy, busyCommunity, chat)
			if chat == busyChats[0] {
				firstBusyAsset = asset
			}
		}
		quietAsset := bindGuard(quiet, quietCommunity, quietGroup)
		interactive := "/start " + managedguard.ManagedAppealStartPrefix + quietAsset.ID
		if !useAppeal {
			challenge, err := r.onboarding.CreateBindChallenge(quiet, quietCommunity, r.botID, "FixtureBot")
			if err != nil {
				t.Fatal(err)
			}
			interactive = "/start bind_" + challenge.Token
		}
		webhookMessage := func(id int, chatID, user int64, chatType, text string) string {
			return fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":%d,"chat":{"type":%q,"id":%d},"from":{"id":%d},"text":%q}}`,
				id, id, time.Now().Add(2*time.Second).Unix(), chatType, chatID, user, text)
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
			postWebhook(webhookMessage(id, chatID, user, chatType, message), webhookSecret, http.StatusOK)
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
		if mainWebhook {
			select {
			case <-webhookRegistered:
			case <-ctx.Done():
				t.Fatal("original main Webhook was not registered")
			}
		}
		var forwardingDone chan struct{}
		var forwarded bool
		var forwardingErr error
		if mixedForwarding {
			forwardingDone = make(chan struct{})
			forwardingCtx, stopForwarding := context.WithTimeout(t.Context(), 10*time.Second)
			go func() {
				defer close(forwardingDone)
				forwarded, forwardingErr = r.ProcessDistribution(forwardingCtx)
			}()
			defer func() {
				stopForwarding()
				<-forwardingDone
			}()
			select {
			case <-forwardingEntered:
			case <-forwardingDone:
				t.Fatalf("busy forwarding ended without waiting at Telegram: %v %v", forwarded, forwardingErr)
			case <-ctx.Done():
				t.Fatal("busy forwarding did not reach Telegram")
			}
		}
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
		const firstProbe, lastProbe = 101, 103
		var retryBody string
		checkProbeRows := func(first, last, wantInbox, wantOriginal int) {
			t.Helper()
			var inbox, original, cases int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM telegram_webhook_inbox
				WHERE account_id=? AND bot_id=? AND update_id BETWEEN ? AND ?`, account, r.botID, first, last).Scan(&inbox); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM original_main_updates
				WHERE bot_id=? AND update_id BETWEEN ? AND ?`, r.botID, first, last).Scan(&original); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM managed_guard_cases
				WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND message_id BETWEEN ? AND ?`,
				busyTenant, busyCommunity, firstBusyAsset.ID, first, last).Scan(&cases); err != nil {
				t.Fatal(err)
			}
			if inbox != wantInbox || original != wantOriginal || cases != wantInbox {
				t.Fatalf("same-group Webhook receipts: inbox=%d original=%d cases=%d; want %d, %d, %d", inbox, original, cases, wantInbox, wantOriginal, wantInbox)
			}
		}
		if account == "main" {
			start := time.Now()
			probeCtx, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
			defer stop()
			results := make(chan int, lastProbe-firstProbe+1)
			for id := firstProbe; id <= lastProbe; id++ {
				body := webhookMessage(id, lockedGroup, 33, "supergroup", "spam while first delete holds the asset lock")
				if id == firstProbe {
					retryBody = body
				}
				go func() { results <- serveWebhook(probeCtx, body, webhookSecret).Code }()
			}
			for range cap(results) {
				select {
				case status := <-results:
					if status != http.StatusServiceUnavailable || probeCtx.Err() != nil {
						t.Fatalf("locked group Webhook did not return 503 before its deadline: HTTP %d, context %v", status, probeCtx.Err())
					}
				case <-probeCtx.Done():
					t.Fatal("same-group Webhook waited on the active delete lock")
				}
			}
			stop()
			checkProbeRows(firstProbe, lastProbe, 0, 0)
			t.Logf("three authenticated same-group updates returned 503 in %s without durable receipts", time.Since(start))
		}
		// Use a durable inbox record for the later same-group item. The guard
		// intake for that group is fenced by its pending delete transaction.
		if err := r.enqueueTask(ctx, account, 1000, "guard", busyTenant, task{
			Asset: firstBusyAsset.ID, Community: busyCommunity, ChatID: busyChats[0], MessageID: 5,
		}); err != nil {
			t.Fatal(err)
		}
		enqueue(6, busyChats[4], 33, "supergroup", "more spam")
		quietQueueStarted := time.Now()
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
			case <-forwardingDone:
				t.Fatalf("busy forwarding ended before the quiet tenant finished: %v %v", forwarded, forwardingErr)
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
		if mixedForwarding || account == "main" {
			quietTenant, _ := tenant.RequireTenantID(quiet)
			quietInteraction := "picker"
			if useAppeal {
				quietInteraction = appealStart
			}
			receipts := time.NewTicker(20 * time.Millisecond)
			defer receipts.Stop()
			for {
				var completed int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM telegram_webhook_inbox
					WHERE account_id=? AND bot_id=? AND tenant_id=? AND status='done'
					AND ((update_id=7 AND kind='guard') OR (update_id=8 AND kind=?))`,
					account, r.botID, quietTenant, quietInteraction).Scan(&completed); err != nil {
					t.Fatal(err)
				}
				if completed == 2 {
					break
				}
				select {
				case <-receipts.C:
				case <-deadline.C:
					t.Fatalf("quiet tenant did not persist both receipts: %d", completed)
				case <-ctx.Done():
					t.Fatal("quiet receipts did not complete")
				}
			}
			select {
			case <-forwardingDone:
				t.Fatal("busy forwarding ended before the quiet receipts were saved")
			case chat := <-busyEnded:
				t.Fatalf("busy guard chat %d ended before the quiet receipts were saved", chat)
			default:
			}
		}
		if mixedForwarding {
			limiter := "MySQL"
			if redisRuntime != nil {
				limiter = "Redis"
			}
			t.Logf("isolated fixture persisted quiet P0 and P1 receipts in %s from enqueue start with busy forwarding and four Guard operations held (%s limiter)", time.Since(quietQueueStarted), limiter)
			close(releaseForwarding)
			select {
			case <-forwardingDone:
				if !forwarded || forwardingErr != nil {
					t.Fatalf("busy forwarding did not finish after release: %v %v", forwarded, forwardingErr)
				}
			case <-ctx.Done():
				t.Fatal("busy forwarding did not finish after release")
			}
			mappings, err := r.distribution.Mappings(busy, busyCommunity, forwardRule.ID)
			if err != nil || len(mappings) != 1 || mappings[0].Status != "sent" || mappings[0].TargetID != deliveredMessage {
				t.Fatalf("busy tenant did not preserve its forwarding receipt: %v %v", mappings, err)
			}
		}
		if account == "main" {
			close(releaseLockedGroup)
			wait, stop := context.WithTimeout(ctx, 2*time.Second)
			defer stop()
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			for {
				var state string
				if err := db.QueryRowContext(wait, `SELECT status FROM telegram_webhook_inbox
					WHERE account_id=? AND bot_id=? AND tenant_id=? AND update_id=1`, account, r.botID, busyTenant).Scan(&state); err != nil {
					t.Fatal(err)
				}
				if state == "done" {
					break
				}
				select {
				case <-wait.Done():
					t.Fatal("released same-group delete did not commit")
				case <-tick.C:
				}
			}
			postWebhook(retryBody, webhookSecret, http.StatusOK)
			postWebhook(retryBody, webhookSecret, http.StatusOK)
			wantOriginal := 0
			if mainWebhook {
				wantOriginal = 1
			}
			checkProbeRows(firstProbe, firstProbe, 1, wantOriginal)
			checkProbeRows(firstProbe+1, lastProbe, 0, 0)
			t.Log("retried a same-group update after releasing the delete lock and observed one durable receipt")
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
