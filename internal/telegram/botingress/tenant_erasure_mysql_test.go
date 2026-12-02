// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
)

func TestMySQLTenantIngressRejectsReceiptsAfterRetirement(t *testing.T) {
	withMySQLIngress(t, func(t *testing.T, db *sql.DB, dialect database.Dialect) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		exec := func(query string, args ...any) {
			t.Helper()
			_, err := db.ExecContext(ctx, query, args...)
			check(err)
		}
		count := func(query string, args ...any) int {
			t.Helper()
			var n int
			check(db.QueryRowContext(ctx, query, args...).Scan(&n))
			return n
		}
		active, retired := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
		exec("INSERT INTO tenants (id,slug,name) VALUES (?, 'ingress-active','Active'),(?, 'ingress-retired','Retired')", active, retired)
		platform := database.NewPlatformDB(db)
		webhook := &Runtime{db: platform, dialect: dialect, account: "main", botID: 99, now: time.Now}
		native := &Runtime{db: platform, dialect: dialect, account: "main-native", botID: 99, now: time.Now}
		assistant := &Runtime{db: platform, dialect: dialect, account: "assistant", botID: 98, now: time.Now}
		custom := &Runtime{db: platform, dialect: dialect, account: "custom-test", botID: 97, customOwner: retired, now: time.Now}
		asset := database.NewUUIDv7Hex()
		proof := task{Asset: asset, User: 701, AppealEvidence: &managedguard.AppealEvidence{Text: "fixture appeal evidence"}}
		nativeEvidence := func(tid string, id int64) error {
			return native.enqueueTask(ctx, native.account, id, appealSubmit, tid, proof)
		}

		check(webhook.enqueueTask(ctx, webhook.account, 100, appealSubmit, active, proof))
		key := sha256.Sum256([]byte("active tenant receipt"))
		routed := 0
		for range 2 {
			check(native.nativeEvent(ctx, active, asset, key, func(id int64) error {
				routed++
				return nativeEvidence(active, id)
			}))
		}
		check(webhook.recordTurn(ctx, active))
		if routed != 1 || count("SELECT COUNT(*) FROM telegram_webhook_inbox WHERE tenant_id=? AND kind=? AND status='pending'", active, appealSubmit) != 2 ||
			count("SELECT COUNT(*) FROM mtproto_ingress_receipts WHERE tenant_id=? AND routed=TRUE", active) != 1 ||
			count("SELECT COUNT(*) FROM telegram_dispatch_turns WHERE tenant_id=?", active) != 1 {
			t.Fatal("active tenant lost inbox, turn, or native dedup state")
		}
		claim := func(runtime *Runtime, tid, partition string, want bool) {
			t.Helper()
			e := entry{tenant: tid, partition: partition, lease: database.NewUUIDv7Hex()}
			locked, err := runtime.acquirePartition(ctx, e, time.Now().UnixMilli())
			if err != nil || locked != want {
				t.Fatalf("claim partition %s: %t, want %t, error %v", partition, locked, want, err)
			}
			if locked {
				runtime.releasePartition(ctx, e)
			}
		}
		claim(webhook, active, "asset:"+asset, true)
		claim(assistant, active, "ai:"+active, true)
		if wait, err := webhook.reserveSend(ctx, active, 701, ratelimit.PriorityInteractive, 1); err != nil || wait != 0 {
			t.Fatalf("active tenant SQL limiter: %v, %v", wait, err)
		}
		retiredAssetPartition := "asset:" + database.NewUUIDv7Hex()
		checkRetiredRouting := func() {
			t.Helper()
			claim(native, retired, retiredAssetPartition, false)
			claim(assistant, retired, "ai:"+retired, false)
			if _, err := webhook.reserveSend(ctx, retired, 702, ratelimit.PriorityInteractive, 1); !errors.Is(err, sharedcache.ErrTenantRoutingCleared) {
				t.Fatalf("retired tenant SQL limiter: %v", err)
			}
			check(custom.floodWait(ctx, 702, time.Minute))
			if count("SELECT COUNT(*) FROM telegram_webhook_partitions WHERE partition_key IN (?,?)", retiredAssetPartition, "ai:"+retired) != 0 ||
				count("SELECT COUNT(*) FROM telegram_webhook_send_limits WHERE bucket_key=? OR account_id=?", "tenant:"+retired, custom.account) != 0 {
				t.Fatal("tenant routing recreated a retired partition or send bucket")
			}
		}

		exec("UPDATE tenants SET status='cooling' WHERE id=?", retired)
		checkRetiredRouting()
		claim(webhook, retired, "user:702", true)
		claim(assistant, retired, "qa:702", true)
		due := time.Now().Add(-time.Second).UnixMilli()
		// Older admitted jobs remain pending during cooling and do not keep
		// the next active tenant from being selected.
		exec(`INSERT INTO telegram_webhook_inbox
			(account_id,bot_id,update_id,tenant_id,partition_key,kind,payload,status,available_at,created_at)
			VALUES (?,?,104,?,?,'guard','{}','pending',?,?)`, webhook.account, webhook.botID, retired, retiredAssetPartition, due, due)
		worked, err := webhook.ProcessOne(ctx)
		if err != nil || !worked || count("SELECT COUNT(*) FROM telegram_webhook_inbox WHERE account_id=? AND update_id=100 AND status='invalid'", webhook.account) != 1 ||
			count("SELECT COUNT(*) FROM telegram_webhook_inbox WHERE account_id=? AND update_id=104 AND status='pending' AND available_at=?", webhook.account, due) != 1 {
			t.Fatalf("cooling partition delayed the active tenant: %t %v", worked, err)
		}
		exec("DELETE FROM telegram_webhook_inbox WHERE account_id=? AND update_id=104", webhook.account)
		check(webhook.enqueueTask(ctx, webhook.account, 101, appealSubmit, retired, proof))
		check(webhook.recordTurn(ctx, retired))
		coolingKey := sha256.Sum256([]byte("cooling tenant receipt"))
		check(native.nativeEvent(ctx, retired, asset, coolingKey, func(id int64) error {
			t.Fatal("a cooling tenant's native update was delivered")
			return nil
		}))
		assertErased := func() {
			t.Helper()
			if count("SELECT COUNT(*) FROM telegram_webhook_inbox WHERE tenant_id=?", retired) != 0 ||
				count("SELECT COUNT(*) FROM mtproto_ingress_receipts WHERE tenant_id=?", retired) != 0 ||
				count("SELECT COUNT(*) FROM telegram_dispatch_turns WHERE tenant_id=?", retired) != 0 {
				t.Fatal("tenant ingress rewrote the retired tenant's state")
			}
		}
		assertErased()

		// A native receipt can commit before erasure. Its delayed inbox write
		// must still be fenced when the delivery callback resumes.
		exec("UPDATE tenants SET status='active' WHERE id=?", retired)
		inFlight := sha256.Sum256([]byte("receipt committed before erasure"))
		check(native.nativeEvent(ctx, retired, asset, inFlight, func(id int64) error {
			if count("SELECT COUNT(*) FROM mtproto_ingress_receipts WHERE tenant_id=? AND routed=FALSE", retired) != 1 {
				t.Fatal("native receipt did not commit before delivery")
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, "DELETE FROM mtproto_ingress_receipts WHERE tenant_id=?", retired); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM tenants WHERE id=?", retired); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			return nativeEvidence(retired, id)
		}))
		check(webhook.enqueueTask(ctx, webhook.account, 102, appealSubmit, retired, proof))
		check(webhook.recordTurn(ctx, retired))
		check(native.nativeEvent(ctx, retired, asset, inFlight, func(id int64) error {
			t.Fatal("a deleted tenant's native update was delivered")
			return nil
		}))
		checkRetiredRouting()
		assertErased()
		check(webhook.enqueueTask(ctx, webhook.account, 103, "", "", task{}))
		if count("SELECT COUNT(*) FROM telegram_webhook_inbox WHERE update_id=103 AND tenant_id='' AND status='ignored'") != 1 {
			t.Fatal("unscoped ignored update lost its dedup receipt")
		}
	})
}
