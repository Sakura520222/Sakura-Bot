// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rolegrants"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLManagedAppealMigrationFromV69(t *testing.T) {
	raw := isolatedMySQLWikiStore(t).DB
	manager := &db.Manager{DB: raw}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(manager.InitDatabase(ctx))
	must(manager.InitComments(ctx))
	must(manager.RunMigrations(ctx))

	var baseline []database.Migration
	var upgrade database.Migration
	for _, migration := range tenantstore.P0Migrations() {
		switch {
		case migration.Version <= 69:
			baseline = append(baseline, migration)
		case migration.Version == 70:
			upgrade = migration
		}
	}
	runner, err := database.NewMigrationRunner(baseline...)
	must(err)
	runner.LockName = "appeal-v70-" + database.NewUUIDv7Hex()
	report, err := runner.Apply(ctx, raw)
	must(err)
	if !slices.Contains(report.Applied, 69) {
		t.Fatalf("fixture did not reach V69: %+v", report)
	}
	repo := tenantstore.NewRepository(manager.PlatformDB())
	workspace, _, err := repo.CreateTenant(ctx, "appeal-upgrade", "Appeal Upgrade", "en-US", "UTC")
	must(err)
	account := database.NewUUIDv7Hex()
	const hook = "https://fixture.example/webhooks/telegram/bot/custom"
	_, err = raw.ExecContext(ctx, `INSERT INTO tenant_custom_bots
		(id,tenant_id,bot_id,username,display_name,generation,status,credential,registered_url,updated_at)
		VALUES (?,?,99,'ExistingBot','Existing Bot',7,'active','{"fixture":"sealed"}',?,CURRENT_TIMESTAMP)`, account, workspace.ID, hook)
	must(err)

	must(runner.Register(upgrade))
	report, err = runner.Apply(ctx, raw)
	must(err)
	if !slices.Equal(report.Applied, []int{70}) {
		t.Fatalf("expected V70 only on upgrade: %+v", report)
	}
	var tables int
	must(raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema=DATABASE() AND table_name IN ('managed_guard_appeals','managed_guard_appeal_prompts','managed_guard_appeal_reviews')`).Scan(&tables))
	if tables != 3 {
		t.Fatalf("missing managed appeal tables: %d", tables)
	}
	checkAccount := func(wantMarker int) {
		t.Helper()
		var bot, generation, marker int
		var username, status, credential, registered string
		must(raw.QueryRowContext(ctx, `SELECT bot_id,username,generation,status,
			JSON_UNQUOTE(JSON_EXTRACT(credential,'$.fixture')),registered_url,appeal_updates_v
			FROM tenant_custom_bots WHERE tenant_id=? AND id=?`, workspace.ID, account).
			Scan(&bot, &username, &generation, &status, &credential, &registered, &marker))
		if bot != 99 || username != "ExistingBot" || generation != 7 || status != "active" ||
			credential != "sealed" || registered != hook || marker != wantMarker {
			t.Fatal("migration changed the existing Custom Bot or initialized its readiness incorrectly")
		}
	}
	checkAccount(0)
	_, err = raw.ExecContext(ctx, `UPDATE tenant_custom_bots SET appeal_updates_v=1 WHERE tenant_id=? AND id=?`, workspace.ID, account)
	must(err)
	report, err = runner.Apply(ctx, raw)
	must(err)
	if len(report.Applied) != 0 || !slices.Contains(report.Skipped, 70) {
		t.Fatalf("V70 applied again on rerun: %+v", report)
	}
	checkAccount(1)
}

func TestMySQLSaaSManagedAppealReview(t *testing.T) {
	raw := isolatedMySQLWikiStore(t).DB
	manager := &db.Manager{DB: raw}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(manager.InitMainDatabase(ctx))
	sqlExec := func(query string, args ...any) {
		t.Helper()
		_, err := raw.ExecContext(ctx, query, args...)
		must(err)
	}
	pdb := manager.PlatformDB()
	store := managedguard.New(pdb.Scoped(), database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	workspace, community, err := repo.CreateTenant(ctx, "managed-appeals", "Managed Appeals", "en-US", "UTC")
	must(err)
	actor := tenant.Context{TenantID: workspace.ID, CommunityID: community.ID, ActorID: database.NewUUIDv7Hex(),
		Roles: []string{tenant.RoleTenantOwner}, Locale: "en-US"}
	sqlExec(`INSERT INTO platform_users(id,username,display_name) VALUES (?,?,'Reviewer')`, actor.ActorID, actor.ActorID)
	sqlExec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES (?,?,'tenant_owner','active')`, actor.TenantID, actor.ActorID)
	sqlExec(`INSERT INTO user_identities(id,user_id,provider,subject,created_at,updated_at)
		VALUES (?,?,?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, database.NewUUIDv7Hex(), actor.ActorID, identity.ProviderTelegramOIDC, "42")
	ctx = tenant.WithContext(ctx, actor)
	chat, err := repo.BindManagedChat(ctx, community.ID, -1002000000099, tenant.ChatTypeSupergroup, "Managed Group", "")
	must(err)
	sibling, err := repo.BindManagedChat(ctx, community.ID, -1002000000100, tenant.ChatTypeSupergroup, "Sibling Group", "")
	must(err)
	create := func(target tenant.ManagedChat, user int64) managedguard.Appeal {
		t.Helper()
		appeal, err := store.OpenAppeal(ctx, target, 99, user, 0)
		must(err)
		must(store.RecordAppealPrompt(ctx, target, appeal, 10))
		must(store.SubmitAppeal(ctx, target, appeal.ID, 99, user, 10, 0,
			managedguard.AppealEvidence{Text: "Evidence", Files: []managedguard.AppealAttachment{{Kind: "document", File: "private-id"}}}))
		appeal, err = store.Appeal(ctx, target, appeal.ID)
		must(err)
		return appeal
	}
	approved, denied, wrongChat := create(*chat, 30), create(*chat, 31), create(*sibling, 32)

	var unbans, downloads, telegramCalls, credentialLookups atomic.Int32
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		telegramCalls.Add(1)
		switch r.URL.Path {
		case "/bot99:main/getChatMember":
			var in struct {
				Chat int64 `json:"chat_id"`
				User int64 `json:"user_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Chat != chat.TelegramChatID {
				t.Errorf("getChatMember escaped appeal group: %+v %v", in, err)
			}
			status := "administrator"
			if in.User != 42 && in.User != 99 {
				status = "kicked"
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"status":%q,"user":{"id":%d,"is_bot":%t},"can_restrict_members":true,"until_date":0}}`,
				status, in.User, in.User == 99)
		case "/bot99:main/unbanChatMember":
			unbans.Add(1)
			var in struct {
				Chat       int64 `json:"chat_id"`
				User       int64 `json:"user_id"`
				OnlyBanned bool  `json:"only_if_banned"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Chat != chat.TelegramChatID || in.User != 30 || !in.OnlyBanned {
				t.Errorf("unsafe unban request: %+v %v", in, err)
			}
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/bot99:main/getFile":
			downloads.Add(1)
			var in struct {
				FileID string `json:"file_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.FileID != "private-id" {
				t.Errorf("incorrect private file: %+v %v", in, err)
			}
			fmt.Fprint(w, `{"ok":true,"result":{"file_id":"private-id","file_path":"documents/evidence.pdf"}}`)
		case "/file/bot99:main/documents/evidence.pdf":
			fmt.Fprint(w, "private evidence")
		default:
			t.Errorf("unexpected Telegram method: %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer telegram.Close()
	srv := &Server{tenantRepo: repo, logger: webTestLogger(), deps: Deps{
		Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nTELEGRAM_BOT_TOKEN=99:main\n"),
		DB:     manager, ManagedGuard: store, BusinessRoles: rolegrants.New(pdb), ControlPlane: true,
		DirectBotAPI: tg.NewDirectBotAPI(tg.WithDirectBaseURL(telegram.URL)),
		BindingBotIdentity: func(context.Context) (int64, string) {
			credentialLookups.Add(1)
			return 99, "ExampleMainBot"
		},
	}}
	mux := http.NewServeMux()
	srv.registerManagedGuard(mux)
	base := "/api/v1/communities/" + chat.CommunityID + "/managed-chats/" + chat.ID + "/guard/appeals"
	request := func(method, url, payload string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, url, strings.NewReader(payload))
		req = req.WithContext(ContextWithUser(ctx, WebUIUser{UserID: actor.ActorID}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != expected {
			t.Fatalf("%s %s: got %d want %d: %s", method, url, w.Code, expected, w.Body.String())
		}
		return w
	}
	list := request(http.MethodGet, base, "", http.StatusOK).Body.String()
	if !strings.Contains(list, approved.ID) || !strings.Contains(list, `"linked_telegram":true`) ||
		!strings.Contains(list, "?start="+managedguard.ManagedAppealStartPrefix+chat.ID) ||
		strings.Contains(list, wrongChat.ID) || strings.Contains(list, "private-id") {
		t.Fatalf("incorrect group-specific appeal list: %s", list)
	}
	request(http.MethodGet, base+"/"+wrongChat.ID+"/files/0/0", "", http.StatusNotFound)
	file := request(http.MethodGet, base+"/"+approved.ID+"/files/0/0", "", http.StatusOK)
	if downloads.Load() != 1 || file.Body.String() != "private evidence" || file.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("incorrect private attachment response")
	}

	read := func(w *httptest.ResponseRecorder) guard.MemberAppealRequest {
		t.Helper()
		var env struct{ Data guard.MemberAppealRequest }
		must(json.Unmarshal(w.Body.Bytes(), &env))
		return env.Data
	}
	const decisionReason = "Reviewed the group evidence / 已核对群组材料"
	queue := func(a managedguard.Appeal, action, reason string) string {
		t.Helper()
		body, err := json.Marshal(guard.MemberAppealDecision{Revision: a.Revision, Action: action, Reason: reason, Key: database.NewUUIDv7Hex()})
		must(err)
		id := read(request(http.MethodPost, base+"/"+a.ID+"/decision", string(body), http.StatusAccepted)).ID
		if id == "" || read(request(http.MethodPost, base+"/"+a.ID+"/decision", string(body), http.StatusAccepted)).ID != id {
			t.Fatal("decision retry did not get the original receipt")
		}
		return base + "/" + a.ID + "/requests/" + id
	}
	approvedReceipt := queue(approved, "approve", decisionReason)
	if got := read(request(http.MethodGet, approvedReceipt, "", http.StatusOK)); got.Status != "pending" || unbans.Load() != 0 {
		t.Fatal("HTTP decision executed without worker")
	}
	must(srv.runManagedAppealBatch(t.Context()))
	if got := read(request(http.MethodGet, approvedReceipt, "", http.StatusOK)); got.Status != "done" ||
		got.AppealStatus != "approved" || got.DecisionReason != decisionReason || unbans.Load() != 1 {
		t.Fatalf("worker did not confirm scoped unban: %+v, unbans %d", got, unbans.Load())
	}
	var resolved struct{ Data guard.MemberAppealPage }
	must(json.Unmarshal(request(http.MethodGet, base+"?resolved=true", "", http.StatusOK).Body.Bytes(), &resolved))
	if len(resolved.Data.Items) != 1 || resolved.Data.Items[0].ID != approved.ID || resolved.Data.Items[0].DecisionReason != decisionReason {
		t.Fatalf("resolved appeal list lost its review reason: %+v", resolved.Data.Items)
	}
	uncertain := create(*chat, 33)
	uncertainReceipt := queue(uncertain, "approve", decisionReason)
	requestID := read(request(http.MethodGet, uncertainReceipt, "", http.StatusOK)).ID
	interrupted, err := store.ClaimAppealReview(ctx, *chat, uncertain.ID, requestID, 99)
	must(err)
	must(store.ArmAppealUnban(ctx, *chat, interrupted))
	sqlExec(`UPDATE managed_guard_appeal_reviews SET available_at=0
		WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND appeal_id=? AND id=?`,
		chat.TenantID, chat.CommunityID, chat.ID, uncertain.ID, requestID)
	callsBeforeRecovery, lookupsBeforeRecovery := telegramCalls.Load(), credentialLookups.Load()
	must(srv.runManagedAppealBatch(t.Context()))
	if got := read(request(http.MethodGet, uncertainReceipt, "", http.StatusOK)); got.Status != "failed" ||
		got.AppealStatus != "pending" || got.Error != managedAppealResultMessage(actor.Locale, "telegram_unban_unconfirmed") ||
		telegramCalls.Load() != callsBeforeRecovery || credentialLookups.Load() != lookupsBeforeRecovery {
		t.Fatalf("recovered armed review repeated dispatch or lost uncertainty: %+v", got)
	}
	more := create(*chat, 34)
	const moreReason = "Please include when the incident happened"
	moreReceipt := queue(more, "more", moreReason)
	must(srv.runManagedAppealBatch(t.Context()))
	if got := read(request(http.MethodGet, moreReceipt, "", http.StatusOK)); got.Status != "done" ||
		got.AppealStatus != "need_info" || got.DecisionReason != moreReason {
		t.Fatalf("request for more evidence lost its reason: %+v", got)
	}
	more, err = store.Appeal(ctx, *chat, more.ID)
	must(err)
	if more.DecisionReason != moreReason {
		t.Fatal("applicant's appeal lost the supplemental evidence request")
	}
	must(store.RecordAppealPrompt(ctx, *chat, more, 11))
	must(store.SubmitAppeal(ctx, *chat, more.ID, 99, 34, 11, 0, managedguard.AppealEvidence{Text: "Additional evidence"}))
	more, err = store.Appeal(ctx, *chat, more.ID)
	must(err)
	const rejectReason = "Supplemental evidence did not change the decision"
	rejectReceipt := queue(more, "reject", rejectReason)
	must(srv.runManagedAppealBatch(t.Context()))
	if got := read(request(http.MethodGet, rejectReceipt, "", http.StatusOK)); got.Status != "done" ||
		got.AppealStatus != "rejected" || got.DecisionReason != rejectReason || unbans.Load() != 1 {
		t.Fatalf("rejection lost its own reason or mutated the ban: %+v", got)
	}
	deniedReceipt := queue(denied, "approve", decisionReason)
	sqlExec(`UPDATE tenant_members SET role='analyst' WHERE tenant_id=? AND user_id=?`, actor.TenantID, actor.ActorID)
	must(srv.runManagedAppealBatch(t.Context()))
	if got := read(request(http.MethodGet, deniedReceipt, "", http.StatusOK)); got.Status != "failed" || got.AppealStatus != "pending" || unbans.Load() != 1 {
		t.Fatalf("persisted review ignored current platform role: %+v, unbans %d", got, unbans.Load())
	}
}
