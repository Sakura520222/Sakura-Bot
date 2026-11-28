// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package lifecycle

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

type botErasureFixture struct {
	scope context.Context
	tid   string
	botID int64
}

func seedBotErasureFixture(t *testing.T, db *sql.DB, name string, botID int64) botErasureFixture {
	t.Helper()
	scope, tid, community := lifecycleTenant(t, db, name)
	tc, ok := tenant.FromContext(scope)
	if !ok {
		t.Fatal("fixture has no tenant context")
	}
	repo := tenantstore.NewRepository(database.NewPlatformDB(db))
	chat, err := repo.BindManagedChat(scope, community, -1000000000000-botID, tenant.ChatTypeChannel, "Fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	account, fence := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
	exec(`INSERT INTO tenant_userbots(id,tenant_id,owner_id,telegram_user_id,state,generation,consented_ms,
		session_box,prompt_box,proof_box,prompt_nonce,prompt_kind,prompt_until,fence,lease_until,online_fence,online_until)
		VALUES(?,?,?,?,'ready',3,1,JSON_OBJECT('fixture','session'),JSON_OBJECT('fixture','prompt'),
		JSON_OBJECT('fixture','proof'),?,'qr',42,?,42,?,42)`, account, tid, tc.ActorID, botID+1000, fence, fence, fence)
	exec(`INSERT INTO userbot_peer_cache(tenant_id,account_id,managed_chat_id,peer_box)
		VALUES(?,?,?,JSON_OBJECT('fixture','peer'))`, tid, account, chat.ID)
	exec(`INSERT INTO userbot_history_jobs(id,tenant_id,community_id,account_id,managed_chat_id,generation,state,
		since_sec,max_messages,invite_box,created_ms)
		VALUES(?,?,?,?,?,3,'queued',1,20,JSON_OBJECT('fixture','invite'),1)`,
		database.NewUUIDv7Hex(), tid, community, account, chat.ID)
	exec(`INSERT INTO tenant_custom_bots(id,tenant_id,bot_id,username,display_name,generation,status,credential,registered_url,updated_at)
		VALUES(?,?,?,'fixture_bot','Fixture',7,'pending',JSON_OBJECT('fixture','bot'),'https://fixture.invalid/registered',CURRENT_TIMESTAMP(6))`,
		database.NewUUIDv7Hex(), tid, botID)
	return botErasureFixture{scope, tid, botID}
}

func TestMySQLTenantBotCredentialsRetiredBeforeStorage(t *testing.T) {
	for _, initialPhase := range []string{"cooling", "sql"} {
		t.Run(initialPhase, func(t *testing.T) {
			db := openLifecycleMySQL(t)
			db.SetMaxOpenConns(1)
			ctx := t.Context()
			retired := seedBotErasureFixture(t, db, "retired-bots", 7651)
			active := seedBotErasureFixture(t, db, "active-bots", 7652)
			s := New(database.NewPlatformDB(db), database.DialectMySQL, nil, "", nil, "")
			now := time.Now().UTC()
			s.now = func() time.Time { return now }
			if err := s.Schedule(retired.scope, retired.tid); err != nil {
				t.Fatal(err)
			}
			now = now.Add(Cooling + time.Second)
			if initialPhase == "sql" {
				// Represent a job advanced by a previous release, with the
				// original Bot rows still intact before its first SQL batch.
				if _, err := db.ExecContext(ctx, "UPDATE tenants SET status='deleting' WHERE id=?", retired.tid); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, "UPDATE tenant_erasure_jobs SET phase='sql' WHERE tenant_id=?", retired.tid); err != nil {
					t.Fatal(err)
				}
			}
			check := func(ctx context.Context, expected int, query string, args ...any) {
				t.Helper()
				var count int
				if err := db.QueryRowContext(ctx, query, args...).Scan(&count); err != nil || count != expected {
					t.Fatalf("credential state: got %d, want %d, error %v for %s", count, expected, err, query)
				}
			}
			checkRetired := func(ctx context.Context) {
				t.Helper()
				check(ctx, 1, `SELECT COUNT(*) FROM tenant_userbots WHERE tenant_id=?
					AND state='disabled' AND generation=4 AND session_box IS NULL AND prompt_box IS NULL AND proof_box IS NULL
					AND prompt_nonce='' AND prompt_kind='' AND prompt_until=0 AND fence='' AND lease_until=0
					AND online_fence='' AND online_until=0`, retired.tid)
				check(ctx, 0, "SELECT COUNT(*) FROM userbot_peer_cache WHERE tenant_id=?", retired.tid)
				check(ctx, 1, "SELECT COUNT(*) FROM userbot_history_jobs WHERE tenant_id=? AND state='cancelled' AND invite_box IS NULL", retired.tid)
				check(ctx, 1, `SELECT COUNT(*) FROM tenant_custom_bots WHERE tenant_id=? AND bot_id=?
					AND status='disabled' AND generation=8 AND credential IS NULL AND registered_url=''`, retired.tid, retired.botID)
			}
			calls := 0
			s.UseTelegramCacheEraser(func(ctx context.Context, tid string, bots []int64) error {
				calls++
				if tid != retired.tid || !slices.Equal(bots, []int64{retired.botID}) {
					t.Fatalf("cleanup did not preserve the retiring Bot's ownership: %v", bots)
				}
				checkRetired(ctx)
				return errors.New("fixture cache unavailable")
			})
			if initialPhase == "cooling" {
				if worked, err := s.Step(ctx); !worked || err != nil {
					t.Fatalf("cooling transition: %v %v", worked, err)
				}
				checkRetired(ctx)
			}
			for range 2 {
				if worked, err := s.Step(ctx); !worked || !errors.Is(err, ErrUnavailable) {
					t.Fatalf("external storage did not pause deletion: %v %v", worked, err)
				}
				checkRetired(ctx)
				now = now.Add(time.Minute + time.Second)
			}
			if calls != 2 {
				t.Fatalf("unexpected cache attempts: %d", calls)
			}
			check(ctx, 1, "SELECT COUNT(*) FROM tenant_erasure_jobs WHERE tenant_id=? AND phase='sql' AND reason_code='storage_unavailable'", retired.tid)
			check(ctx, 1, `SELECT COUNT(*) FROM tenant_userbots WHERE tenant_id=? AND state='ready'
				AND generation=3 AND session_box IS NOT NULL AND proof_box IS NOT NULL AND fence<>'' AND online_until=42`, active.tid)
			check(ctx, 1, "SELECT COUNT(*) FROM userbot_peer_cache WHERE tenant_id=?", active.tid)
			check(ctx, 1, "SELECT COUNT(*) FROM userbot_history_jobs WHERE tenant_id=? AND state='queued' AND invite_box IS NOT NULL", active.tid)
			check(ctx, 1, "SELECT COUNT(*) FROM tenant_custom_bots WHERE tenant_id=? AND status='pending' AND generation=7 AND credential IS NOT NULL", active.tid)
		})
	}
}
