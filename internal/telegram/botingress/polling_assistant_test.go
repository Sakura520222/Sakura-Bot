package botingress

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInPlaceQAOwnershipAndGuard(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "polling.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	// The Guard fixture also declares authorization tables used by the assistant.
	schema := strings.ReplaceAll(sqliteSchema+assistantFixture+guardFixture, "CREATE TABLE ", "CREATE TABLE IF NOT EXISTS ")
	if _, err = db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	env := filepath.Join(t.TempDir(), ".env")
	if err = os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=41:main\nQA_BOT_TOKEN=42:qa\nSAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nSAKURA_MULTI_REPLICA=false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var replies int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var b struct {
			User int64 `json:"user_id"`
			Chat int64 `json:"chat_id"`
		}
		_ = json.NewDecoder(req.Body).Decode(&b)
		switch req.URL.Path {
		case "/bot42:qa/getChatMember":
			fmt.Fprintf(w, `{"ok":true,"result":{"status":"administrator","user":{"id":%d,"is_bot":%t},"can_manage_chat":true,"can_delete_messages":true}}`, b.User, b.User == 42)
		case "/bot42:qa/sendMessage":
			replies++
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":33}}`)
		default:
			t.Errorf("unexpected method %s", req.URL.Path)
		}
	}))
	defer api.Close()
	r, err := NewPollingAssistant(config.New(env, filepath.Join(t.TempDir(), "cfg.json")), database.NewPlatformDB(db), database.DialectSQLite, tg.NewDirectBotAPI(tg.WithDirectBaseURL(api.URL)), nil)
	if err != nil || r.Handler != nil || r.publicURL != "" {
		t.Fatalf("polling assistant %v", err)
	}
	ctx := t.Context()
	other, comm, err := r.repo.CreateTenant(ctx, "other", "Other", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	foreignCtx := tenant.WithContext(ctx, tenant.Context{TenantID: other.ID, CommunityID: comm.ID})
	const foreignID int64 = -1001222333
	c, err := r.repo.BindManagedChat(foreignCtx, comm.ID, foreignID, tenant.ChatTypeSupergroup, "Foreign", "")
	if err != nil {
		t.Fatal(err)
	}
	must := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	must(`INSERT INTO tenants(id,slug,name,status,default_locale,timezone) VALUES(?,'default','Default','active','en-US','UTC')`, tenant.DefaultTenantID)
	must(`INSERT INTO communities(id,tenant_id,slug,name,locale,telegram_admin_sync_policy) VALUES(?,?,'default','Default','en-US','sync_moderator')`, tenant.DefaultCommunityID, tenant.DefaultTenantID)
	def, err := r.repo.BindManagedChat(tenant.WithContext(ctx, tenant.DefaultSelfHostedContext("owner", "en-US")), tenant.DefaultCommunityID, -1001222555, tenant.ChatTypeSupergroup, "Default", "")
	if err != nil {
		t.Fatal(err)
	}
	must(`INSERT INTO platform_users(id,status) VALUES('member','active')`)
	must(`INSERT INTO user_identities(user_id,provider,subject) VALUES('member','telegram_oidc','66')`)
	must(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,'member','tenant_owner','active')`, other.ID)
	message := func(id, user, chat int64, kind, text, extra string) string {
		return fmt.Sprintf(`{"update_id":%d,"message":{"message_id":5,"date":%d,"chat":{"id":%d,"type":%q},"from":{"id":%d},"text":%q%s}}`, id, time.Now().Unix(), chat, kind, user, text, extra)
	}
	check := func(raw string, want bool) {
		t.Helper()
		got, err := r.RoutePollingAssistant(ctx, []byte(raw))
		if err != nil || got != want {
			t.Fatalf("route %s: %v %v", raw, got, err)
		}
	}
	check(message(1, 22, 22, "private", "/ask original question", ""), false)
	check(message(2, 22, def.TelegramChatID, "supergroup", "/ask original question", ""), false)
	check(message(3, 22, -1009900112, "supergroup", "ordinary legacy input", ""), false)
	check(message(4, 66, 66, "private", "/listchannels", ""), true)
	check(message(5, 66, foreignID, "supergroup", "/listchannels", ""), true)
	check(message(6, 66, -1009900112, "supergroup", "/ask inherited?", ""), true)
	check(message(7, 22, foreignID, "supergroup", "ordinary input", ""), true)
	check(fmt.Sprintf(`{"update_id":8,"callback_query":{"from":{"id":22},"message":{"chat":{"id":%d,"type":"supergroup"}},"data":"qa:verify"}}`, foreignID), true)
	check(fmt.Sprintf(`{"update_id":9,"edited_channel_post":{"chat":{"id":%d,"type":"channel"}}}`, foreignID), true)
	check(message(10, 22, 22, "private", "/ask -1009900112 news q", ""), true)
	check(message(11, 22, 22, "private", "/start", ""), false)
	must(`INSERT INTO managed_guard_policies(tenant_id,community_id,managed_chat_id,revision,enabled_since,mode,rules_json) VALUES(?,?,?,1,1,'observe','[]')`, other.ID, comm.ID, c.ID)
	must(`INSERT INTO managed_guard_cases(tenant_id,community_id,managed_chat_id,id,message_id,sender_id,bot_id,source_time,update_id,policy_revision,rule_id,target,evidence,status,reviewed,updated_at) VALUES(?,?,?,'case',33,99,41,1,10,1,'r','notify','fixture','observed',FALSE,1)`, other.ID, comm.ID, c.ID)
	raw := message(12, 66, foreignID, "supergroup", "/guard_review", fmt.Sprintf(`,"reply_to_message":{"message_id":33,"chat":{"id":%d}}`, foreignID))
	check(raw, true)
	check(raw, true)
	ok, err := r.ProcessOne(ctx)
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	var reviewed bool
	if err = db.QueryRow(`SELECT reviewed FROM managed_guard_cases WHERE tenant_id=? AND id='case'`, other.ID).Scan(&reviewed); err != nil || !reviewed || replies != 1 {
		t.Fatal(reviewed, replies, err)
	}
	// Once claimed by a tenant, even a duplicate delivered after unbinding can never become legacy input.
	if err = r.repo.RemoveManagedChat(foreignCtx, comm.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	check(raw, true)
}
