// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

const appealIngressFixture = `
CREATE TABLE custom_bot_chat_bindings(tenant_id TEXT,managed_chat_id TEXT,account_id TEXT,PRIMARY KEY(tenant_id,managed_chat_id));
CREATE TABLE tenant_custom_bots(tenant_id TEXT,bot_id INTEGER,generation INTEGER,status TEXT);
CREATE TABLE mtproto_ingress_receipts(id INTEGER PRIMARY KEY,bot_id INTEGER,event_hash BLOB,tenant_id TEXT,asset_id TEXT,created_ms INTEGER,routed BOOLEAN DEFAULT FALSE,UNIQUE(bot_id,event_hash));
CREATE TABLE managed_guard_appeals(
    tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,id TEXT PRIMARY KEY,
    bot_id INTEGER,user_id INTEGER,ban_until INTEGER,status TEXT,revision INTEGER,
    active_key INTEGER,prompt_id INTEGER DEFAULT 0,evidence_json TEXT,opened_at INTEGER,updated_at INTEGER,
    decision_reason TEXT NOT NULL DEFAULT '',ban_changed BOOLEAN NOT NULL DEFAULT FALSE,
    UNIQUE(tenant_id,community_id,managed_chat_id,user_id,active_key)
);
CREATE TABLE managed_guard_appeal_prompts(tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,appeal_id TEXT,bot_id INTEGER,user_id INTEGER,prompt_id INTEGER,PRIMARY KEY(bot_id,user_id,prompt_id));
CREATE TABLE managed_guard_appeal_reviews(tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,appeal_id TEXT,status TEXT,result_code TEXT,lease_id TEXT,unban_armed BOOLEAN NOT NULL DEFAULT FALSE,updated_at INTEGER);
`

func TestManagedAppealApplicantIngress(t *testing.T) {
	for _, mode := range []string{"main", "main-native", "custom"} {
		t.Run(mode, func(t *testing.T) { exerciseAppealApplicantIngress(t, mode) })
	}
}

func exerciseAppealApplicantIngress(t *testing.T, mode string) {
	const (
		chatID = -1001112228697
		userID = 38
		botID  = 99
		prompt = 5
	)
	ctx := t.Context()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "appeal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.ExecContext(ctx, sqliteSchema+appealIngressFixture); err != nil {
		t.Fatal(err)
	}
	pdb := database.NewPlatformDB(db)
	repo := tenantstore.NewRepository(pdb)
	ten, community, err := repo.CreateTenant(ctx, "appeal-fixture", "Appeal fixture", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	scope := tenant.WithContext(ctx, tenant.Context{TenantID: ten.ID, CommunityID: community.ID, ActorID: "test-fixture"})
	chat, err := repo.BindManagedChat(scope, community.ID, chatID, tenant.ChatTypeSupergroup, "Verified group", "")
	if err != nil {
		t.Fatal(err)
	}
	var prompts, acknowledgements, memberChecks, decisions atomic.Int32
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			ChatID int64  `json:"chat_id"`
			UserID int64  `json:"user_id"`
			Text   string `json:"text"`
			Markup struct {
				ForceReply bool `json:"force_reply"`
			} `json:"reply_markup"`
		}
		if json.NewDecoder(req.Body).Decode(&body) != nil {
			t.Error("cannot decode Telegram request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.URL.Path {
		case "/bot99:appeal/getChatMember":
			memberChecks.Add(1)
			if body.ChatID != chatID || body.UserID != userID {
				t.Errorf("unexpected live check: %+v", body)
			}
			fmt.Fprint(w, `{"ok":true,"result":{"status":"kicked","user":{"id":38,"is_bot":false},"until_date":0}}`)
		case "/bot99:appeal/sendMessage":
			if body.ChatID != userID {
				t.Errorf("reply sent to unexpected account: %d", body.ChatID)
			}
			if body.Markup.ForceReply {
				prompts.Add(1)
				if !strings.Contains(body.Text, chat.Title) {
					t.Errorf("unlocalized appeal prompt: %q", body.Text)
				}
				fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, prompt)
				return
			}
			if strings.HasPrefix(body.Text, "Rejected") {
				decisions.Add(1)
				if !strings.Contains(body.Text, "Review reason") {
					t.Errorf("private decision omitted its reason: %q", body.Text)
				}
				fmt.Fprint(w, `{"ok":true,"result":{"message_id":14}}`)
				return
			}
			if acknowledgements.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`)
				return
			}
			if body.Text != "Awaiting review" {
				t.Errorf("unexpected submission acknowledgement: %q", body.Text)
			}
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":12}}`)
		default:
			t.Errorf("unexpected Telegram request: %s", req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer apiServer.Close()
	api := tg.NewDirectBotAPI(tg.WithDirectBaseURL(apiServer.URL))
	now := time.Now()
	r := &Runtime{account: mode, token: "99:appeal", db: pdb, dialect: database.DialectSQLite, repo: repo, api: api,
		guard: managedguard.New(pdb.Scoped(), database.DialectSQLite), botID: botID, now: func() time.Time { return now }}
	if mode == "custom" {
		account := database.NewUUIDv7Hex()
		if _, err := db.ExecContext(ctx, "INSERT INTO custom_bot_chat_bindings VALUES(?,?,?)", ten.ID, chat.ID, account); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO tenant_custom_bots VALUES(?,99,1,'active')", ten.ID); err != nil {
			t.Fatal(err)
		}
		r.account, r.customOwner, r.customGeneration, r.customAppealReady = "custom-"+account, ten.ID, 1, true
	}
	start := "/start " + managedguard.ManagedAppealStartPrefix + chat.ID
	deliver := func(update, message, user int, extra string) {
		t.Helper()
		raw := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"chat":{"id":%d,"type":"private"},"from":{"id":%d},%s}}`, update, message, user, user, extra)
		if err := r.acceptUpdate(ctx, r.account, int64(update), json.RawMessage(raw)); err != nil {
			t.Fatal(err)
		}
	}
	process := func(want bool) {
		t.Helper()
		if worked, err := r.ProcessOne(ctx); err != nil || worked != want {
			t.Fatalf("process appeal worked=%v, wanted %v, error=%v", worked, want, err)
		}
	}
	if mode == "main-native" {
		first := &mtproto.IncomingMessage{ChatID: userID, SenderID: userID, ID: 1, Date: now, Text: start, IsPrivate: true}
		if !IsNativeManagedAppealMessage(first) {
			t.Fatal("native start was dropped at dispatcher boundary")
		}
		if err := r.NativeMessage(ctx, first, false, false); err != nil {
			t.Fatal(err)
		}
	} else {
		deliver(1, 1, userID, fmt.Sprintf(`"text":%q`, start))
	}
	process(true)
	_, appealID, err := managedguard.ResolveAppealPrompt(ctx, pdb, botID, userID, prompt)
	if prompts.Load() != 1 || err != nil || appealID == "" {
		t.Fatalf("prompt receipt missing: prompts=%d id=%q err=%v", prompts.Load(), appealID, err)
	}
	now = now.Add(10 * time.Second)
	deliver(100, 10, userID+1, `"text":"someone else's prompt","reply_to_message":{"message_id":5,"chat":{"id":39}}`)
	process(false)
	var nativeReply *mtproto.IncomingMessage
	if mode == "main-native" {
		nativeReply = &mtproto.IncomingMessage{ChatID: userID, SenderID: userID, ID: 10, Date: now, Text: "My evidence", IsPrivate: true, ReplyToMsgID: prompt}
		if err := r.NativeMessage(ctx, nativeReply, false, false); err != nil {
			t.Fatal(err)
		}
	} else {
		deliver(101, 10, userID, `"caption":"My evidence","photo":[{"file_id":"small"},{"file_id":"full"}],"reply_to_message":{"message_id":5,"chat":{"id":38}}`)
	}
	process(true)
	now = now.Add(10 * time.Second)
	process(true)
	a, err := r.guard.Appeal(scope, *chat, appealID)
	if err != nil || a.Status != "pending" || a.Prompt != 0 || len(a.Evidence) != 1 || a.Evidence[0].Text != "My evidence" || a.Evidence[0].SourceMessageID != 10 {
		t.Fatalf("unexpected recorded evidence: %+v %v", a, err)
	}
	if mode != "main-native" && (len(a.Evidence[0].Files) != 1 || a.Evidence[0].Files[0].File != "full") {
		t.Fatalf("unexpected photo attachment: %+v", a.Evidence[0].Files)
	}
	if nativeReply != nil {
		if claimed, err := r.ClaimsNativeManagedAppeal(ctx, nativeReply); err != nil || !claimed {
			t.Fatalf("legacy path could consume already recorded managed reply: %v %v", claimed, err)
		}
		stale := *nativeReply
		stale.ID++
		if claimed, err := r.ClaimsNativeManagedAppeal(ctx, &stale); err != nil || !claimed {
			t.Fatalf("legacy path could consume a new reply to a used managed prompt: %v %v", claimed, err)
		}
		if err := r.NativeMessage(ctx, &stale, false, false); err != nil {
			t.Fatal(err)
		}
	} else {
		deliver(103, 11, userID, `"text":"Late reply","reply_to_message":{"message_id":5,"chat":{"id":38}}`)
	}
	process(false)
	if memberChecks.Load() != 3 || acknowledgements.Load() != 2 {
		t.Fatalf("unexpected Telegram calls: checks=%d acknowledgements=%d", memberChecks.Load(), acknowledgements.Load())
	}
	if mode == "main-native" {
		v := mtproto.ParticipantEvent{ChatID: chatID, UserID: userID, Date: now, PrevBannedRights: mtproto.BannedRights{ViewMessages: true}, QTS: 3}
		if err := r.NativeMember(ctx, v); err != nil {
			t.Fatal(err)
		}
	} else {
		banChanged := fmt.Sprintf(`{"update_id":102,"chat_member":{"chat":{"id":%d,"type":"supergroup"},"date":%d,"old_chat_member":{"status":"kicked","user":{"id":38}},"new_chat_member":{"status":"left","user":{"id":38}}}}`, chatID, now.Unix())
		if err := r.acceptUpdate(ctx, r.account, 102, json.RawMessage(banChanged)); err != nil {
			t.Fatal(err)
		}
	}
	process(true)
	a, err = r.guard.Appeal(scope, *chat, appealID)
	if err != nil || a.Status != "superseded" {
		t.Fatalf("changed ban left an active appeal: %+v %v", a, err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE managed_guard_appeals SET status='rejected',decision_reason=? WHERE id=?", "Review reason", appealID); err != nil {
		t.Fatal(err)
	}
	if mode == "main-native" {
		m := &mtproto.IncomingMessage{ChatID: userID, SenderID: userID, ID: 20, Date: now, Text: start, IsPrivate: true}
		if err := r.NativeMessage(ctx, m, false, false); err != nil {
			t.Fatal(err)
		}
	} else {
		deliver(104, 20, userID, fmt.Sprintf(`"text":%q`, start))
	}
	process(true)
	if decisions.Load() != 1 || prompts.Load() != 1 {
		t.Fatalf("same ban should show its latest rejection: decisions=%d prompts=%d", decisions.Load(), prompts.Load())
	}
}
