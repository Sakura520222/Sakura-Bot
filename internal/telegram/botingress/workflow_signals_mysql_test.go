package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMySQLWorkflowTelegramSignals(t *testing.T) { withMySQLIngress(t, testTelegramSignals) }
func testTelegramSignals(t *testing.T, db *sql.DB, d database.Dialect) {
	const ga = int64(-1000080000011)
	const gb = int64(-1000080000012)
	ctx := t.Context()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			Chat int64 `json:"chat_id"`
			User int64 `json:"user_id"`
		}
		if r.URL.Path != "/bot99:test/getChatMember" || json.NewDecoder(r.Body).Decode(&m) != nil || m.Chat != ga {
			t.Error("unexpected Telegram operation")
			w.WriteHeader(403)
			return
		}
		status := "member"
		if m.User == 99 {
			status = "administrator"
		}
		if m.User == 666 {
			status = "left"
		}
		fmt.Fprintf(w, `{"ok":true,"result":{"user":{"id":%d,"is_bot":%t},"status":%q}}`, m.User, m.User == 99, status)
	}))
	defer upstream.Close()
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if e := os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=99:test\nTELEGRAM_WEBHOOK_SECRET=synthetic-flow\n"), 0600); e != nil {
		t.Fatal(e)
	}
	cfg := config.New(env, filepath.Join(dir, "config.json"))
	pdb := database.NewPlatformDB(db)
	f := automation.New(pdb, d, nil)
	api := tg.NewDirectBotAPI(tg.WithDirectBaseURL(upstream.URL))
	r, e := NewMain(cfg, pdb, d, api, nil)
	if e != nil {
		t.Fatal(e)
	}
	r.UseWorkflowSignals(f)
	native, e := NewNativeMain(cfg, pdb, d, api, nil)
	if e != nil {
		t.Fatal(e)
	}
	native.UseWorkflowSignals(f)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := db.Exec(q, args...); e != nil {
			t.Fatal(e)
		}
	}
	count := func(want int, q string, args ...any) {
		t.Helper()
		var n int
		if e := db.QueryRow(q, args...).Scan(&n); e != nil || n != want {
			t.Fatalf("got %d want %d for %s: %v", n, want, q, e)
		}
	}
	seed := func(name string, peer int64) (context.Context, *tenant.ManagedChat) {
		t.Helper()
		ten, c, e := r.repo.CreateTenant(ctx, name, name, "en-US", "UTC")
		if e != nil {
			t.Fatal(e)
		}
		uid := database.NewUUIDv7Hex()
		exec("INSERT INTO platform_users(id,username,display_name) VALUES(?,?,?)", uid, name, name)
		exec("INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')", ten.ID, uid)
		scoped := tenant.WithContext(ctx, tenant.Context{TenantID: ten.ID, CommunityID: c.ID, ActorID: uid, Roles: []string{tenant.RoleTenantOwner}})
		chat, e := r.repo.BindManagedChat(scoped, c.ID, peer, tenant.ChatTypeSupergroup, name, "")
		if e != nil {
			t.Fatal(e)
		}
		return scoped, chat
	}
	a, channel := seed("flow-a", ga)
	b, foreign := seed("flow-b", gb)
	rule := func(c context.Context, chat *tenant.ManagedChat, kind, condition string, steps []automation.Step) (automation.Rule, error) {
		return f.Save(c, chat.CommunityID, "", 0, true, automation.Definition{Name: kind, Trigger: kind, Asset: chat.ID, Contains: condition, Then: steps, Otherwise: []automation.Step{{Kind: "notice", Text: "other branch"}}, AllowTags: true})
	}
	for _, item := range []struct {
		c    context.Context
		chat *tenant.ManagedChat
	}{{a, channel}, {b, foreign}} {
		if _, e := rule(item.c, item.chat, automation.MemberJoined, "invited", []automation.Step{{Kind: "notice", Text: "invited"}}); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = rule(a, channel, automation.GuardReport, "report", []automation.Step{{Kind: "approval"}, {Kind: "tag", Text: "approved tag"}}); e != nil {
		t.Fatal(e)
	}
	if _, e = f.Save(b, foreign.CommunityID, "", 0, true, automation.Definition{Name: "wrong", Trigger: automation.MemberJoined, Asset: channel.ID, Then: []automation.Step{{Kind: "notice", Text: "wrong"}}}); !errors.Is(e, automation.ErrMissing) {
		t.Fatal("foreign asset accepted", e)
	}
	if _, e = r.guard.Configure(a, *channel, managedguard.Policy{Mode: "observe", Rules: []guard.GuardRule{{ID: "test", Kind: "keyword", Target: "message", Value: "unrelated", Action: "delete"}}}); e != nil {
		t.Fatal(e)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/telegram/bot/{account_id}", r.Handler)
	send := func(body string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/webhooks/telegram/bot/main", strings.NewReader(body))
		req.Header.Set(botapi.HeaderSecretToken, "synthetic-flow")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("webhook %d: %s", w.Code, w.Body.String())
		}
	}
	at := time.Now().Add(2 * time.Second).Unix()
	chat := fmt.Sprintf(`{"id":%d,"type":"supergroup"}`, ga)
	event := fmt.Sprintf(`{"update_id":10,"chat_member":{"chat":%s,"from":{"id":777},"date":%d,"old_chat_member":{"status":"left","user":{"id":44}},"new_chat_member":{"status":"member","user":{"id":44}}}}`, chat, at)
	send(event)
	send(event)
	send(fmt.Sprintf(`{"update_id":11,"message":{"message_id":20,"chat":%s,"from":{"id":777},"date":%d,"new_chat_members":[{"id":44},{"id":99,"is_bot":true}]}}`, chat, at))
	nativeJoin := mtproto.ParticipantEvent{ChatID: ga, ActorID: 777, UserID: 44, Date: time.Unix(at, 0), IsPresent: true, Kind: "add"}
	if e = native.NativeMember(ctx, nativeJoin); e != nil {
		t.Fatal(e)
	}
	process := func(rt *Runtime) {
		t.Helper()
		v, e := rt.ProcessOne(ctx)
		if !v || e != nil {
			t.Fatalf("ingress %v %v", v, e)
		}
	}
	next := func() {
		t.Helper()
		worked, e := f.ProcessOne(ctx)
		if !worked || e != nil {
			t.Fatalf("workflow %v %v", worked, e)
		}
	}
	process(r)
	process(r)
	process(native)
	next()
	count(1, "SELECT COUNT(*) FROM workflow_signals WHERE tenant_id=? AND kind='member.joined'", channel.TenantID)
	count(1, "SELECT COUNT(*) FROM workflow_actions WHERE tenant_id=? AND detail='invited'", channel.TenantID)
	// Two rapid real joins can share one Telegram second. The second service and
	// chat_member receipts are one further fact, not duplicates of the first.
	send(strings.Replace(event, `"update_id":10`, `"update_id":110`, 1))
	send(fmt.Sprintf(`{"update_id":111,"message":{"message_id":120,"chat":%s,"from":{"id":777},"date":%d,"new_chat_members":[{"id":44}]}}`, chat, at))
	process(r)
	process(r)
	next()
	count(2, "SELECT COUNT(*) FROM workflow_actions WHERE tenant_id=? AND detail='invited'", channel.TenantID)
	count(0, "SELECT COUNT(*) FROM workflow_runs WHERE tenant_id=?", foreign.TenantID)
	report := func(up, msg, author int64) string {
		return fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"from":{"id":%d},"chat":%s,"date":%d,"text":"/report","reply_to_message":{"message_id":18,"chat":%s}}}`, up, msg, author, chat, at, chat)
	}
	send(report(12, 21, 777))
	send(report(12, 21, 777))
	send(report(13, 22, 666))
	// Lose the first attempt while creating the action outbox. Neither the case nor the
	// report may commit separately. A subsequent consumer resumes the original inbox item.
	exec("CREATE TRIGGER fixture_signal_stop BEFORE INSERT ON event_outbox FOR EACH ROW BEGIN IF NEW.kind='guard.report' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic stop'; END IF; END")
	process(r)
	count(0, "SELECT COUNT(*) FROM managed_guard_reports WHERE tenant_id=?", channel.TenantID)
	exec("DROP TRIGGER fixture_signal_stop")
	exec("UPDATE telegram_webhook_inbox SET available_at=0 WHERE account_id='main' AND bot_id=99 AND update_id=12")
	process(r)
	process(r)
	next()
	count(1, "SELECT COUNT(*) FROM managed_guard_cases WHERE tenant_id=? AND message_id=18 AND status='reported'", channel.TenantID)
	count(1, "SELECT COUNT(*) FROM managed_guard_reports WHERE tenant_id=?", channel.TenantID)
	if e := r.guard.ReviewMessage(a, *channel, 18); e != nil {
		t.Fatal(e)
	}
	count(1, "SELECT COUNT(*) FROM managed_guard_cases WHERE tenant_id=? AND message_id=18 AND update_id>0 AND reviewed=TRUE", channel.TenantID)
	count(1, "SELECT COUNT(*) FROM managed_guard_audit WHERE tenant_id=? AND event='report.received'", channel.TenantID)
	count(1, "SELECT COUNT(*) FROM workflow_runs WHERE tenant_id=? AND state='approval'", channel.TenantID)
	count(0, "SELECT COUNT(*) FROM workflow_asset_tags WHERE tenant_id=?", channel.TenantID)
	send(report(15, 24, 778))
	process(r)
	count(1, "SELECT COUNT(*) FROM managed_guard_cases WHERE tenant_id=? AND message_id=18 AND reviewed=FALSE", channel.TenantID)
	nativeReport := &mtproto.IncomingMessage{ChatID: ga, ID: 23, SenderID: 777, Date: time.Unix(at, 0), Text: "/report", IsSupergroup: true, ReplyToMsgID: 19}
	for range 2 {
		if e := native.NativeMessage(ctx, nativeReport, false, false); e != nil {
			t.Fatal(e)
		}
	}
	process(native)
	count(1, "SELECT COUNT(*) FROM managed_guard_reports WHERE tenant_id=? AND target_id=19", channel.TenantID)
	// A binding disabled while a verified Telegram update is queued must cancel it.
	send(fmt.Sprintf(`{"update_id":14,"message":{"message_id":25,"chat":%s,"from":{"id":777},"date":%d,"new_chat_members":[{"id":88}]}}`, chat, at))
	exec("UPDATE managed_chats SET enabled=FALSE WHERE tenant_id=? AND id=?", channel.TenantID, channel.ID)
	process(r)
	count(2, "SELECT COUNT(*) FROM workflow_signals WHERE tenant_id=? AND kind='member.joined'", channel.TenantID)
}
