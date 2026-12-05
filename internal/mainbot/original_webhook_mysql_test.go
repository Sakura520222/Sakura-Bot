// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

func exerciseOriginalDiscussionQueue(t *testing.T, db *database.PlatformDB, actor context.Context) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const botID int64 = 901
	const source int64 = -1000000000201
	const linked int64 = -1000000000202
	const unrelated int64 = -1000000000203
	repository := tenantstore.NewRepository(db)
	asset, err := repository.BindManagedChat(actor, tenant.DefaultCommunityID, source, tenant.ChatTypeChannel, "original source", "")
	must(err)

	env := filepath.Join(t.TempDir(), ".env")
	settings := "SAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nSAKURA_MAIN_TRANSPORT=webhook\n" +
		"TELEGRAM_BOT_TOKEN=901:fixture\nTELEGRAM_WEBHOOK_SECRET=fixture-secret\n" +
		"TELEGRAM_WEBHOOK_PUBLIC_URL=https://fixture.test/webhooks/telegram/bot/main\n" +
		"SAKURA_MASTER_KEK=" + strings.Repeat("19", 32) + "\n"
	must(os.WriteFile(env, []byte(settings), 0600))
	cfg := config.New(env, filepath.Join(filepath.Dir(env), "config.json"))
	var requests atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot901:fixture/getChat" {
			t.Error("unexpected Bot API request")
			http.NotFound(w, r)
			return
		}
		if requests.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"type":"channel","linked_chat_id":%d}}`, source, linked)
	}))
	defer telegram.Close()
	defer resume()
	api := tg.NewDirectBotAPI(tg.WithDirectBaseURL(telegram.URL))
	ownership := newLegacyOwnership(cfg, repository, db.Raw(), nil)
	queue, err := originalQueue(cfg, db, botID, ownership, api)
	must(err)
	must(queue.ActivateWebhook(ctx, cfg.Env.Get("TELEGRAM_WEBHOOK_PUBLIC_URL"), func(context.Context) (originalwebhook.RemoteReceiver, error) {
		return originalwebhook.RemoteReceiver{}, nil
	}))
	runtime, err := botingress.NewMain(cfg, db, database.DialectMySQL, api, nil)
	must(err)
	runtime.UseOriginalQueue(queue)
	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/telegram/bot/{account_id}", runtime.Handler)
	ingest := func(id, group int64) {
		t.Helper()
		now := time.Now().Unix()
		raw := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":%d,"chat":{"type":"supergroup","id":%d},"from":{"id":17},"text":"synthetic discussion text","forward_origin":{"type":"channel","date":%d,"message_id":91,"chat":{"type":"channel","id":%d}}}}`,
			id, id, now, group, now, source)
		call, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer stop()
		req := httptest.NewRequestWithContext(call, "POST", "/webhooks/telegram/bot/main", strings.NewReader(raw))
		req.Header.Set(botapi.HeaderSecretToken, "fixture-secret")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatal("webhook intake", rec.Code)
		}
	}
	ingest(11, linked)
	if requests.Load() != 0 {
		t.Fatal("webhook intake made a synchronous linkage request")
	}
	var delivered []int64
	process := func() error {
		worked, err := queue.ProcessOne(ctx, func(_ context.Context, event mtproto.WebhookEvent) error {
			if event.Message == nil || event.Message.Text != "synthetic discussion text" {
				return fmt.Errorf("missing protected original event")
			}
			delivered = append(delivered, event.ChatID)
			return nil
		})
		if err == nil && !worked {
			return fmt.Errorf("original worker did not verify the queued discussion")
		}
		return err
	}
	first := make(chan error, 1)
	go func() { first <- process() }()
	select {
	case <-started:
	case err := <-first:
		t.Fatal("original worker never checked the discussion", err)
	case <-time.After(4 * time.Second):
		t.Fatal("original worker did not begin verification")
	}
	ingest(11, linked) // Telegram can retry while verification is waiting.
	ingest(12, unrelated)
	if requests.Load() != 1 {
		t.Fatal("waiting verification affected webhook intake")
	}
	var captured int
	must(db.Raw().QueryRowContext(ctx, `SELECT COUNT(*) FROM original_main_updates
		WHERE bot_id=? AND tenant_id=? AND status='pending' AND body IS NOT NULL`, botID, tenant.DefaultTenantID).Scan(&captured))
	if captured != 2 {
		t.Fatal("candidate discussions were not queued before verification")
	}
	resume()
	must(<-first)
	must(process())
	if requests.Load() != 2 || len(delivered) != 1 || delivered[0] != linked {
		t.Fatal("original worker did not apply verified discussion ownership", requests.Load(), delivered)
	}
	var status string
	must(db.Raw().QueryRowContext(ctx, `SELECT status FROM original_main_updates
		WHERE bot_id=? AND update_id=12 AND tenant_id=? AND body IS NULL`, botID, tenant.DefaultTenantID).Scan(&status))
	if status != "discarded" {
		t.Fatal("unrelated discussion was not discarded", status)
	}

	_, legacyID := mtproto.ParseMarkedPeerID(source)
	legacy, err := wiki.NewStore(db.Raw()).RegisterChannel(ctx,
		wiki.ChannelEntity{ID: legacyID, Title: "Pinned Wiki fixture", Username: "pinnedfixture", Broadcast: true}, "@pinnedfixture")
	must(err)
	_, err = db.Raw().ExecContext(ctx, `UPDATE wiki_channels SET enabled=TRUE,managed_chat_id=?,telegram_chat_id=?
		WHERE tenant_id=? AND id=?`, asset.ID, source, tenant.DefaultTenantID, legacy.ID)
	must(err)
	allowed, err := ownership.wiki(ctx, source)
	must(err)
	if !allowed {
		t.Fatal("live pinned Wiki channel was rejected")
	}
	must(repository.RemoveManagedChat(actor, tenant.DefaultCommunityID, asset.ID))
	allowed, err = ownership.wiki(ctx, source)
	must(err)
	if allowed || ownership.allow(ctx, source) {
		t.Fatal("a detached Wiki row reopened the original main receiver")
	}
}
