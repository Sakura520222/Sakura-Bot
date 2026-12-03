// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestMySQLAssistantReplyStorage(t *testing.T) {
	withMySQLIngress(t, func(t *testing.T, db *sql.DB, dialect database.Dialect) {
		ctx := t.Context()
		r := &Runtime{db: database.NewPlatformDB(db), dialect: dialect, account: "assistant", botID: 43, now: time.Now}
		tid := tenant.DefaultTenantID
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := db.ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		working := func(id int64) entry {
			t.Helper()
			e := entry{id: id, tenant: tid, lease: database.NewUUIDv7Hex()}
			exec(`INSERT INTO telegram_webhook_inbox(account_id,bot_id,update_id,tenant_id,kind,payload,partition_key,status,lease_id,available_at,created_at)
				VALUES(?, ?, ?, ?, 'assistant', '{}', 'fixture', 'working', ?, 0, 0)`, r.account, r.botID, e.id, e.tenant, e.lease)
			return e
		}

		legacy := working(1)
		exec(`INSERT INTO assistant_replies(tenant_id,bot_id,update_id,chunks,evidence,next_part,expires_at) VALUES(?,?,?,'["old","续😊"]','[]',1,0)`, tid, r.botID, legacy.id)
		if got, ok, err := r.loadReply(ctx, legacy); err != nil || !ok || got.text != "续😊" || got.part != 1 || got.count != 2 {
			t.Fatalf("read inline fixture: found=%t part=%d count=%d err=%v", ok, got.part, got.count, err)
		}
		tiny := working(2)
		if _, err := r.storeReply(ctx, tiny, "小答 😊", nil); err != nil {
			t.Fatal(err)
		}
		var inline string
		if err := db.QueryRowContext(ctx, `SELECT chunks FROM assistant_replies WHERE tenant_id=? AND bot_id=? AND update_id=?`, tid, r.botID, tiny.id).Scan(&inline); err != nil || inline != `["小答 😊"]` {
			t.Fatalf("small reply was not stored inline: %v", err)
		}

		// json.Marshal escapes each '<' as six bytes. Exercise the real
		// MEDIUMTEXT boundary without putting a 16 MiB fixture in the repository.
		text := strings.Repeat("<", assistantInlineReplyBytes/6+1) + "尾 😊"
		chunks := splitTelegram(text)
		large := working(3)
		stale := large
		stale.lease = database.NewUUIDv7Hex()
		if _, err := r.storeReply(ctx, stale, text, nil); !errors.Is(err, ErrAssistantConflict) {
			t.Fatalf("stale lease accepted: %v", err)
		}
		if _, exists, err := r.loadReply(ctx, large); err != nil || exists {
			t.Fatalf("stale lease persisted a reply: %t %v", exists, err)
		}
		refs := []knowledgearchive.Source{{MessageID: 55, Revision: 7, Text: "source text is not stored with the reply"}}
		out, err := r.storeReply(ctx, large, text, refs)
		if err != nil || out.text != chunks[0] || out.count != len(chunks) {
			t.Fatalf("large reply store: count=%d err=%v", out.count, err)
		}
		if err := db.QueryRowContext(ctx, `SELECT chunks FROM assistant_replies WHERE tenant_id=? AND bot_id=? AND update_id=?`, tid, r.botID, large.id).Scan(&inline); err != nil || inline != assistantShardedReply {
			t.Fatalf("large reply marker: %v", err)
		}
		var older []string
		if err := json.Unmarshal([]byte(inline), &older); err != nil || len(older) != 0 {
			t.Fatal("a pre-V78 reader could treat the marker as sendable")
		}
		var parts, bytes int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(OCTET_LENGTH(part_text)),0) FROM assistant_reply_parts
			WHERE tenant_id=? AND bot_id=? AND update_id=?`, tid, r.botID, large.id).Scan(&parts, &bytes); err != nil || parts != len(chunks) || bytes != len(text) {
			t.Fatalf("stored parts: count=%d bytes=%d err=%v", parts, bytes, err)
		}
		last := len(chunks) - 1
		exec(`UPDATE assistant_replies SET next_part=? WHERE tenant_id=? AND bot_id=? AND update_id=?`, last, tid, r.botID, large.id)
		if reply, ok, err := r.loadReply(ctx, large); err != nil || !ok || reply.part != last || reply.count != len(chunks) || reply.text != chunks[last] ||
			len(reply.refs) != 1 || reply.refs[0].MessageID != refs[0].MessageID || reply.refs[0].Revision != refs[0].Revision || reply.refs[0].Text != "" {
			t.Fatalf("recovered reply cursor/evidence: found=%t part=%d count=%d err=%v", ok, reply.part, reply.count, err)
		}
		if err := r.finish(ctx, large, "rejected"); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM assistant_reply_parts WHERE tenant_id=? AND bot_id=? AND update_id=?`, tid, r.botID, large.id).Scan(&parts); err != nil || parts != 0 {
			t.Fatalf("reply cleanup did not cascade: count=%d err=%v", parts, err)
		}
	})
}

func TestMySQLAssistantReplyCheckpoint(t *testing.T) {
	withMySQLIngress(t, func(t *testing.T, db *sql.DB, dialect database.Dialect) {
		clock := time.Now().UTC()
		r := &Runtime{db: database.NewPlatformDB(db), dialect: dialect, account: "assistant", botID: 43, now: func() time.Time { return clock }}
		e := entry{id: 410, tenant: tenant.DefaultTenantID, lease: database.NewUUIDv7Hex()}
		ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: e.tenant})
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := db.ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO telegram_webhook_inbox(account_id,bot_id,update_id,tenant_id,kind,payload,partition_key,status,lease_id,available_at,created_at)
			VALUES(?,?,?,?,'assistant','{}','fixture','working',?,?,?)`, r.account, r.botID, e.id, e.tenant, e.lease, clock.Add(time.Minute).UnixMilli(), clock.UnixMilli())
		callID := database.NewUUIDv7Hex()
		key := "completion:" + r.assistantRequestKey(e)
		const text = "checkpoint answer 😊"
		refs := []knowledgearchive.Source{{MessageID: 55, Revision: 7}}
		checkpoint := func(snapshot entry) error {
			return r.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
				now := clock.Format("2006-01-02 15:04:05.000000")
				if _, err := tx.ExecContext(ctx, `INSERT INTO billing_exposures(id,tenant_id,idempotency_key,model,reserved_micros,status,expires_at,created_at,updated_at)
					VALUES(?,?,?,'fixture',0,'open',?,?,?)`, callID, e.tenant, key, now, now, now); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO billing_inference_calls(id,tenant_id,billing_mode,provider,model,state,retry_at,created_at,updated_at)
					VALUES(?,?,'byok','fixture','fixture','ready',?,?,?)`, callID, e.tenant, now, now, now); err != nil {
					return err
				}
				return r.assistantCheckpoint(snapshot)(ctx, tx, callID, text, refs)
			})
		}
		stale := e
		stale.lease = database.NewUUIDv7Hex()
		if err := checkpoint(stale); !errors.Is(err, ErrAssistantConflict) {
			t.Fatalf("unowned checkpoint lease: %v", err)
		}
		if claimed, _, err := r.assistantAccounting(ctx, e); err != nil || claimed {
			t.Fatalf("ledger survived rejected checkpoint: %t %v", claimed, err)
		}
		if err := checkpoint(e); err != nil {
			t.Fatal(err)
		}
		var marker string
		if err := db.QueryRowContext(ctx, `SELECT chunks FROM assistant_replies WHERE tenant_id=? AND bot_id=? AND update_id=?`, e.tenant, r.botID, e.id).Scan(&marker); err != nil || marker != "null" {
			t.Fatalf("checkpoint must not be deliverable by a V78 worker: %q %v", marker, err)
		}
		if reply, exists, err := r.loadReply(ctx, e); err != nil || !exists || !reply.awaitingLedger || reply.text != "" {
			t.Fatalf("ready reply leaked before settlement: found=%t waiting=%t err=%v", exists, reply.awaitingLedger, err)
		}
		exec(`UPDATE billing_inference_calls SET state='settled' WHERE tenant_id=? AND id=?`, e.tenant, callID)
		if reply, exists, err := r.loadReply(ctx, e); err != nil || !exists || reply.awaitingLedger || reply.text != text || reply.count != 1 {
			t.Fatalf("settled reply did not resume: found=%t count=%d err=%v", exists, reply.count, err)
		}
		exec(`DELETE FROM billing_inference_calls WHERE tenant_id=? AND id=?`, e.tenant, callID)
		if _, exists, err := r.loadReply(ctx, e); !exists || !errors.Is(err, errInvalidAssistantReply) {
			t.Fatalf("checkpoint without settlement must fail closed: found=%t err=%v", exists, err)
		}
		clock = clock.Add(24 * time.Hour)
		if err := r.prune(ctx); err != nil {
			t.Fatal(err)
		}
		var parts int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM assistant_reply_parts WHERE tenant_id=? AND bot_id=? AND update_id=?`, e.tenant, r.botID, e.id).Scan(&parts); err != nil || parts != 0 {
			t.Fatalf("expired reply parts=%d err=%v", parts, err)
		}
	})
}
