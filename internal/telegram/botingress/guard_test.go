// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

const guardFixture = `
CREATE TABLE guard_subject_blocks(tenant_id TEXT,user_id INTEGER,PRIMARY KEY(tenant_id,user_id));
CREATE TABLE guard_chat_exemptions(tenant_id TEXT,chat_id INTEGER,user_id INTEGER,PRIMARY KEY(tenant_id,chat_id,user_id));
CREATE TABLE guard_legacy_namespaces(tenant_id TEXT PRIMARY KEY);
CREATE TABLE managed_guard_policies (tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,revision INTEGER,enabled_since INTEGER,mode TEXT,rules_json TEXT,PRIMARY KEY(tenant_id,community_id,managed_chat_id),FOREIGN KEY(managed_chat_id) REFERENCES managed_chats(id) ON DELETE CASCADE);
CREATE TABLE managed_guard_cases (tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,id TEXT UNIQUE,message_id INTEGER,sender_id INTEGER,bot_id INTEGER,source_time INTEGER,update_id INTEGER,policy_revision INTEGER,rule_id TEXT,target TEXT,evidence TEXT,status TEXT,reviewed BOOLEAN,updated_at INTEGER,PRIMARY KEY(tenant_id,community_id,managed_chat_id,message_id),FOREIGN KEY(tenant_id,community_id,managed_chat_id) REFERENCES managed_guard_policies(tenant_id,community_id,managed_chat_id) ON DELETE CASCADE);
CREATE TABLE managed_guard_audit (tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,id TEXT,actor TEXT,event TEXT,case_id TEXT,policy_revision INTEGER,occurred_at INTEGER,PRIMARY KEY(tenant_id,community_id,managed_chat_id,id),FOREIGN KEY(tenant_id,community_id,managed_chat_id) REFERENCES managed_guard_policies(tenant_id,community_id,managed_chat_id) ON DELETE CASCADE);
`

func TestManagedGuardDelivery(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "guard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA foreign_keys=ON;" + sqliteSchema + guardFixture + assistantFixture); err != nil {
		t.Fatal(err)
	}
	exerciseGuard(t, db, database.DialectSQLite)
}
func TestMySQLManagedGuardDelivery(t *testing.T) { withMySQLIngress(t, exerciseGuard) }

func exerciseGuard(t *testing.T, db *sql.DB, dialect database.Dialect) {
	const chatID int64 = -1001112223344
	var deleted, checks atomic.Int32
	var ambiguous atomic.Int32
	var hasRights atomic.Bool
	hasRights.Store(true)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Chat int64 `json:"chat_id"`
			User int64 `json:"user_id"`
			Msg  int64 `json:"message_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Chat != chatID {
			t.Error("incorrect Telegram destination")
			return
		}
		switch r.URL.Path {
		case "/bot99:guard/getChatMember":
			checks.Add(1)
			status := "member"
			if req.User == 99 || req.User == 22 {
				status = "administrator"
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"user":{"id":%d,"is_bot":%t},"status":%q,"can_delete_messages":%t}}`, req.User, req.User == 99, status, hasRights.Load())
		case "/bot99:guard/deleteMessage":
			if req.Msg == 14 {
				if ambiguous.Add(1) == 1 {
					fmt.Fprint(w, "lost receipt")
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: message to delete not found"}`)
				return
			}
			if req.Msg != 4 {
				t.Errorf("unexpected deletion %d", req.Msg)
			}
			deleted.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/bot99:guard/sendMessage":
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":501}}`)
		default:
			t.Error("unexpected Telegram method")
		}
	}))
	defer fixture.Close()
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if err := os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=99:guard\nTELEGRAM_WEBHOOK_SECRET=guard-fixture\nTELEGRAM_WEBHOOK_PUBLIC_URL=\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(env, filepath.Join(dir, "config.json"))
	newRuntime := func() *Runtime {
		r, err := NewMain(cfg, database.NewPlatformDB(db), dialect, tg.NewDirectBotAPI(tg.WithDirectBaseURL(fixture.URL)), nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r, worker := newRuntime(), newRuntime()
	tick := time.Now().Add(10 * time.Second)
	worker.now = func() time.Time { return tick }
	r.now = worker.now
	ctx := t.Context()
	makeTenant := func(slug string) (context.Context, string) {
		ten, c, err := r.repo.CreateTenant(ctx, slug, slug, "en-US", "UTC")
		if err != nil {
			t.Fatal(err)
		}
		return tenant.WithContext(ctx, tenant.Context{TenantID: ten.ID, CommunityID: c.ID, ActorID: "test-operator"}), c.ID
	}
	a, ca := makeTenant("guard-a")
	b, cb := makeTenant("guard-b")
	bind := func(c context.Context, community string) *tenant.ManagedChat {
		chat, err := r.repo.BindManagedChat(c, community, chatID, tenant.ChatTypeSupergroup, "managed", "")
		if err != nil {
			t.Fatal(err)
		}
		return chat
	}
	chat := bind(a, ca)
	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/telegram/bot/{account_id}", r.Handler)
	date := time.Now().Unix() + 3
	send := func(up, msg, actor int64, text string, edited bool, entity string) {
		t.Helper()
		kind := "message"
		version := int64(0)
		if edited {
			kind = "edited_message"
			version = date + 1
		}
		raw := fmt.Sprintf(`{"update_id":%d,"%s":{"chat":{"type":"supergroup","id":%d},"message_id":%d,"from":{"id":%d},"date":%d,"edit_date":%d,"text":%q%s}}`, up, kind, chatID, msg, actor, date, version, text, entity)
		req := httptest.NewRequest("POST", "/webhooks/telegram/bot/main", strings.NewReader(raw))
		req.Header.Set(botapi.HeaderSecretToken, "guard-fixture")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("webhook %d: %d %s", up, w.Code, w.Body.String())
		}
	}
	process := func() {
		t.Helper()
		if worked, err := worker.ProcessOne(ctx); !worked || err != nil {
			t.Fatalf("process %v %v", worked, err)
		}
		tick = tick.Add(4 * time.Second)
	}
	list := func() []managedguard.Case {
		out, err := r.guard.Cases(a, *chat)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	assertState := func(msg int64, want string) {
		t.Helper()
		for _, c := range list() {
			if c.MessageID == msg && c.Status == want {
				return
			}
		}
		t.Fatalf("message %d expected state %s, cases=%+v", msg, want, list())
	}
	send(1, 1, 33, "SPAM", false, "")
	if len(list()) != 0 || checks.Load() != 0 {
		t.Fatal("captured before opt in")
	}
	rules := []guard.GuardRule{{ID: "spam", Target: "message", Kind: "keyword", Value: "spam", Action: "delete"}, {ID: "blocked-url", Target: "link", Kind: "keyword", Value: "bad.test", Action: "delete"}}
	p, err := r.guard.Configure(a, *chat, managedguard.Policy{Mode: "observe", Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	send(2, 2, 33, "sPaM", false, "")
	send(2, 2, 33, "sPaM", false, "")
	assertState(2, "recorded")
	if _, err = r.guard.Configure(b, *chat, p); !errors.Is(err, tenant.ErrCrossTenantAccess) {
		t.Fatal("cross tenant configuration")
	}
	if _, err = r.guard.Configure(a, *chat, managedguard.Policy{Mode: "off"}); !errors.Is(err, managedguard.ErrConflict) {
		t.Fatal("stale save")
	}
	p.Mode = "delete"
	p, err = r.guard.Configure(a, *chat, p)
	if err != nil {
		t.Fatal(err)
	}
	if p.Revision != 2 || checks.Load() != 0 || deleted.Load() != 0 {
		t.Fatal("observe mode sent a Telegram request")
	}
	// A real, unlinked group admin may review an existing observation in sync mode.
	send(52, 52, 22, "/guard_review", false, fmt.Sprintf(`,"reply_to_message":{"message_id":2,"chat":{"id":%d}}`, chatID))
	process()
	for _, c := range list() {
		if c.MessageID == 2 && !c.Reviewed {
			t.Fatal("live Telegram moderator review was not applied")
		}
	}
	if _, err = db.Exec("UPDATE communities SET telegram_admin_sync_policy='strict_webui_only' WHERE tenant_id=? AND id=?", chat.TenantID, ca); err != nil {
		t.Fatal(err)
	}
	send(53, 53, 22, "/guard_review", false, fmt.Sprintf(`,"reply_to_message":{"message_id":2,"chat":{"id":%d}}`, chatID))
	process()
	var decision string
	if err = db.QueryRow("SELECT status FROM telegram_webhook_inbox WHERE account_id='main' AND update_id=53").Scan(&decision); err != nil || decision != "rejected" {
		t.Fatal("unlinked administrator passed strict policy")
	}
	send(3, 3, 22, "spam", false, "")
	process()
	assertState(3, "exempt")
	send(4, 4, 33, "link", false, `,"entities":[{"type":"text_link","offset":0,"length":4,"url":"https://bad.test/x"}]`)
	send(4, 4, 33, "link", false, "")
	process()
	assertState(4, "deleted")
	send(5, 5, 33, "spam", false, "")
	send(6, 5, 33, "corrected", true, "")
	process()
	assertState(5, "cleared")
	send(9, 6, 33, "safe edit", true, "")
	send(8, 6, 33, "spam", false, "")
	if ok, err := worker.ProcessOne(ctx); ok || err != nil {
		t.Fatal("late original revived a clean edit")
	}
	hasRights.Store(false)
	send(10, 10, 33, "spam", false, "")
	process()
	assertState(10, "denied")
	hasRights.Store(true)
	send(11, 11, 33, "spam", false, "")
	for _, c := range list() {
		if c.MessageID == 11 {
			if err = r.guard.Review(a, *chat, c.ID, c.Update); err != nil {
				t.Fatal(err)
			}
		}
	}
	process()
	assertState(11, "dismissed")
	send(14, 14, 33, "spam", false, "")
	process()
	assertState(14, "queued")
	process()
	assertState(14, "absent")
	if ambiguous.Load() != 2 {
		t.Fatal("uncertain Telegram deletion not reconciled")
	}
	send(12, 12, 33, "spam", false, "")
	p.Mode = "off"
	p, err = r.guard.Configure(a, *chat, p)
	if err != nil {
		t.Fatal(err)
	}
	process()
	assertState(12, "superseded")
	p.Mode = "delete"
	if _, err = r.guard.Configure(a, *chat, p); err != nil {
		t.Fatal(err)
	}
	send(13, 13, 33, "spam", false, "")
	audit, err := r.guard.Audit(a, *chat)
	if err != nil || len(audit) < 7 {
		t.Fatalf("missing audit %d %v", len(audit), err)
	}
	if err = r.repo.RemoveManagedChat(a, ca, chat.ID); err != nil {
		t.Fatal(err)
	}
	other := bind(b, cb)
	process()
	out, err := r.guard.Cases(b, *other)
	if err != nil || len(out) > 0 || deleted.Load() != 1 {
		t.Fatalf("rebind data or moderation leak %d %v", deleted.Load(), err)
	}
}
