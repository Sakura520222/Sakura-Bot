// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-sql-driver/mysql"
)

func TestMySQLMainCutoverDrainsHostedInbox(t *testing.T) {
	withMySQLIngress(t, func(t *testing.T, raw *sql.DB, d database.Dialect) {
		ctx := t.Context()
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		exec := func(query string, args ...any) {
			t.Helper()
			_, err := raw.ExecContext(ctx, query, args...)
			must(err)
		}
		const bot = 124
		const endpoint = "https://fixture.test/webhooks/telegram/bot/main"
		dir := t.TempDir()
		env := filepath.Join(dir, ".env")
		must(os.WriteFile(env, []byte("SAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nSAKURA_MAIN_TRANSPORT=webhook\n"+
			"TELEGRAM_BOT_TOKEN=124:fixture\nTELEGRAM_WEBHOOK_SECRET=fixture-secret\nTELEGRAM_WEBHOOK_PUBLIC_URL="+endpoint+"\n"), 0600))
		cfg := config.New(env, filepath.Join(dir, "config.json"))
		pdb, api := database.NewPlatformDB(raw), tg.NewDirectBotAPI()
		webhook, err := NewMain(cfg, pdb, d, api, nil)
		must(err)
		native, err := NewNativeMain(cfg, pdb, d, api, nil)
		must(err)
		queue := originalwebhook.New(pdb, bot, nil, originalwebhook.Policy{})
		webhook.UseOriginalQueue(queue)
		must(queue.ActivateNative(ctx, nil))
		now := time.Now().UnixMilli()
		exec(`UPDATE main_bot_transport SET observed_since_ms=?,heartbeat_ms=? WHERE bot_id=?`, now-2000, now, bot)
		remote := func(context.Context) (originalwebhook.RemoteReceiver, error) {
			return originalwebhook.RemoteReceiver{}, nil
		}
		toWebhook := func() error { return queue.ActivateWebhook(ctx, endpoint, remote) }
		toNative := func() error { return queue.ActivateNative(ctx, func(context.Context) error { return nil }) }
		job := task{User: 31}
		assertMode := func(want string) {
			t.Helper()
			var mode string
			must(raw.QueryRowContext(ctx, `SELECT mode FROM main_bot_transport WHERE bot_id=?`, bot).Scan(&mode))
			if mode != want {
				t.Fatalf("receiver changed to %s, want %s", mode, want)
			}
		}

		// The actual producer shares the same row the cutover must lock.
		receipt, err := raw.BeginTx(ctx, nil)
		must(err)
		defer receipt.Rollback()
		must(native.lockMainInboxTransport(ctx, receipt))
		cutover, err := raw.BeginTx(ctx, nil)
		must(err)
		defer cutover.Rollback()
		var mode string
		err = cutover.QueryRowContext(ctx, `SELECT mode FROM main_bot_transport WHERE bot_id=? FOR UPDATE NOWAIT`, bot).Scan(&mode)
		var locked *mysql.MySQLError
		if !errors.As(err, &locked) || locked.Number != 3572 {
			t.Fatalf("another connection could take the transport while a hosted write held its fence: %v", err)
		}
		must(cutover.Rollback())
		must(receipt.Rollback())

		assertDrain := func(outgoing *Runtime, id int64, oldMode string, switchMode func() error) {
			t.Helper()
			must(outgoing.enqueueTask(ctx, outgoing.account, id, "agent_preview", tenant.DefaultTenantID, job))
			for _, state := range []string{"pending", "working", "sending"} {
				exec(`UPDATE telegram_webhook_inbox SET status=? WHERE account_id=? AND bot_id=? AND update_id=?`, state, outgoing.account, bot, id)
				if err := switchMode(); !errors.Is(err, originalwebhook.ErrHostedInboxNotDrained) {
					t.Fatalf("%s queue in state %s did not block handover: %v", outgoing.account, state, err)
				}
				assertMode(oldMode)
				var stored string
				must(raw.QueryRowContext(ctx, `SELECT status FROM telegram_webhook_inbox WHERE account_id=? AND bot_id=? AND update_id=?`,
					outgoing.account, bot, id).Scan(&stored))
				if stored != state {
					t.Fatalf("handover modified an undrained receipt: %s, want %s", stored, state)
				}
			}
		}
		assertDrain(native, 1, "mtproto", toWebhook)
		if err := queue.PrepareWebhook(ctx, endpoint, remote); !errors.Is(err, originalwebhook.ErrHostedInboxNotDrained) {
			t.Fatalf("the preparation command missed undrained hosted work: %v", err)
		}
		exec(`UPDATE telegram_webhook_inbox SET status='unknown',payload='' WHERE account_id='main-native' AND bot_id=? AND update_id=1`, bot)
		exec(`INSERT INTO telegram_webhook_inbox (account_id,bot_id,update_id,kind,payload,partition_key,status,available_at,created_at)
			VALUES('main-native',?,1,'agent_preview','{}','user:31','pending',?,?),('assistant',?,1,'agent_preview','{}','user:31','pending',?,?)`,
			bot+1, now, now, bot, now, now)
		must(queue.PrepareWebhook(ctx, endpoint, remote))
		must(toWebhook())
		assertMode("webhook")
		if err := native.enqueueTask(ctx, native.account, 2, "agent_preview", tenant.DefaultTenantID, job); !errors.Is(err, originalwebhook.ErrNativeInactive) {
			t.Fatalf("an outgoing MTProto producer enqueued after cutover: %v", err)
		}

		assertDrain(webhook, 3, "webhook", toNative)
		exec(`UPDATE telegram_webhook_inbox SET status='done',payload='' WHERE account_id='main' AND bot_id=? AND update_id=3`, bot)
		must(toNative())
		assertMode("mtproto")
		if err := webhook.enqueueTask(ctx, webhook.account, 4, "agent_preview", tenant.DefaultTenantID, job); !errors.Is(err, originalwebhook.ErrWebhookInactive) {
			t.Fatalf("an outgoing Webhook producer enqueued after cutover: %v", err)
		}
		var leaked int
		must(raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM telegram_webhook_inbox WHERE bot_id=? AND update_id IN (2,4)`, bot).Scan(&leaked))
		if leaked != 0 {
			t.Fatalf("%d receipts were stranded by producer races", leaked)
		}
	})
}
