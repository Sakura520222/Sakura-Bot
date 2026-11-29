// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	db "github.com/Sakura520222/Sakura-Bot/internal/db"
	guarddb "github.com/Sakura520222/Sakura-Bot/internal/db/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type appealTelegramFixture struct {
	guard.TelegramOps
	canBan     bool
	rightsDown bool
	unbanned   []int64
}

func (f *appealTelegramFixture) Permissions(_ context.Context, _, user int64) (*mtproto.ParticipantPermissions, error) {
	return &mtproto.ParticipantPermissions{IsAdmin: user == 42, CanBanUsers: user == 42 && f.canBan}, nil
}

func (f *appealTelegramFixture) Rights(_ context.Context, _, user int64) (mtproto.BannedRights, error) {
	if f.rightsDown {
		return mtproto.BannedRights{}, errors.New("rights unavailable")
	}
	for _, unbanned := range f.unbanned {
		if unbanned == user {
			return mtproto.BannedRights{}, nil
		}
	}
	return mtproto.BannedRights{ViewMessages: true}, nil
}

func (f *appealTelegramFixture) Unban(_ context.Context, _, user int64) error {
	f.unbanned = append(f.unbanned, user)
	return nil
}

func TestMySQLManagedMemberAppeals(t *testing.T) {
	raw := isolatedMySQLWikiStore(t).DB
	legacy := tenant.DefaultSelfHostedContext(tenant.LegacyAdminActorID, "en-US")
	ctx := tenant.WithContext(t.Context(), legacy)
	manager := &db.Manager{DB: raw}
	if err := manager.InitMainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	records := guarddb.New(raw)
	if err := records.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if err := manager.EnsureLegacyTenantColumns(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := raw.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	pdb := manager.PlatformDB()
	repo := tenantstore.NewRepository(pdb)
	otherTenant, otherCommunity, err := repo.CreateTenant(ctx, "other-fixture", "Other", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	other := tenant.Context{TenantID: otherTenant.ID, CommunityID: otherCommunity.ID, ActorID: database.NewUUIDv7Hex(),
		Roles: []string{tenant.RoleTenantOwner}, Locale: "en-US"}
	groups := func(scope tenant.Context, seniorChat int64) *tenant.ManagedChat {
		t.Helper()
		chat, err := repo.BindManagedChat(tenant.WithContext(ctx, scope), scope.CommunityID, seniorChat, tenant.ChatTypeSupergroup, "Fixture group", "")
		if err != nil {
			t.Fatal(err)
		}
		return chat
	}
	first := groups(legacy, -1002100100021)
	second := groups(legacy, -1002100100022)
	outside := groups(other, -1002100100023)
	actor := tenant.Context{TenantID: legacy.TenantID, CommunityID: legacy.CommunityID, ActorID: database.NewUUIDv7Hex(),
		Roles: []string{tenant.RoleTenantOwner}, Locale: "en-US"}
	exec(`INSERT INTO platform_users(id,username,display_name,status,locale,timezone,created_at,updated_at)
		VALUES(?,?,'Reviewer','active','en-US','UTC',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, actor.ActorID, actor.ActorID)
	exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status,created_at,updated_at)
		VALUES(?,?,'tenant_owner','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, actor.TenantID, actor.ActorID)
	exec(`INSERT INTO user_identities(id,user_id,provider,subject,created_at,updated_at)
		VALUES(?,?,?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, database.NewUUIDv7Hex(), actor.ActorID, identity.ProviderTelegramOIDC, "42")

	create := func(chat *tenant.ManagedChat, user int64, state, statement string) string {
		t.Helper()
		caseID, appealID := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
		parts, _ := json.Marshal([]any{caseID, "ban", "done", 0})
		signature := sha256.Sum256(parts)
		data, _ := json.Marshal(map[string]any{
			"source_signature": hex.EncodeToString(signature[:]),
			"source":           map[string]any{"action": "ban", "status": "done"},
			"evidence": []map[string]any{{"text": statement, "at": "2026-11-29T00:00:00Z",
				"files": []map[string]any{{"type": "document", "file_id": "internal-file-id"}}}},
		})
		exec(`INSERT INTO moderation_cases(id,tenant_id,community_id,event_key,chat_id,user_id,action,status,payload,created_at,updated_at)
			VALUES(?,?,?,?,?,?,'ban','done','{}',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, caseID, chat.TenantID, chat.CommunityID, caseID, chat.TelegramChatID, user)
		exec(`INSERT INTO moderation_appeals(id,case_id,tenant_id,chat_id,user_id,status,published_revision,payload,retry_at,created_at,updated_at)
			VALUES(?,?,?,?,?,?,1,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, appealID, caseID, chat.TenantID, chat.TelegramChatID, user, state, data)
		return appealID
	}
	ownGroupAppeal := create(first, 90, "pending", "Visible appeal")
	crossGroupAppeal := create(second, 91, "pending", "Other group appeal")
	otherTenantAppeal := create(outside, 92, "pending", "Other tenant appeal")
	draft := create(first, 93, "draft", "Private draft")
	revoked := create(first, 94, "pending", "Revocation fixture")
	telegramRevoked := create(first, 95, "pending", "Telegram revocation fixture")
	own := create(first, 42, "pending", "Reviewer is the appellant")
	oldRequest := strings.Repeat("a", 64)
	if err := records.Reader(ctx, func(st *guarddb.Store) error {
		return st.QueueRequest(ctx, otherTenantAppeal, 42, "reject", 1, 42, 1, "Scoped fixture", oldRequest)
	}); err != nil {
		t.Fatal(err)
	}

	const attachment = "isolated attachment"
	var fileRequests int
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fileRequests++
		switch r.URL.Path {
		case "/bot99:fixture/getFile":
			var body struct {
				FileID string `json:"file_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.FileID != "internal-file-id" {
				t.Error("incorrect stored file identifier", err)
			}
			fmt.Fprint(w, `{"ok":true,"result":{"file_id":"internal-file-id","file_unique_id":"unique","file_path":"documents/evidence.pdf"}}`)
		case "/file/bot99:fixture/documents/evidence.pdf":
			fmt.Fprint(w, attachment)
		default:
			t.Error("unexpected file request")
			w.WriteHeader(404)
		}
	}))
	defer files.Close()
	ops := &appealTelegramFixture{canBan: true}
	config := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nREPORT_ADMIN_IDS=42\nQA_BOT_TOKEN=99:fixture\n")
	service := guard.NewService(records, config, ops, nil, nil)
	srv := &Server{tenantRepo: repo, deps: Deps{
		Config: config, Guard: service, ManagedGuard: managedguard.New(pdb.Scoped(), database.DialectMySQL),
		DirectBotAPI: tg.NewDirectBotAPI(tg.WithDirectBaseURL(files.URL)),
	}}
	mux := http.NewServeMux()
	srv.registerManagedGuard(mux)
	base := func(chat *tenant.ManagedChat) string {
		return "/api/v1/communities/" + chat.CommunityID + "/managed-chats/" + chat.ID + "/guard/appeals"
	}
	call := func(who tenant.Context, method, path, body string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(ContextWithUser(tenant.WithContext(ctx, who), WebUIUser{UserID: who.ActorID}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != expected {
			t.Fatalf("%s: got %d want %d, %s", method, w.Code, expected, w.Body.String())
		}
		return w
	}
	readReceipt := func(route string) guard.MemberAppealRequest {
		t.Helper()
		var result struct{ Data guard.MemberAppealRequest }
		w := call(actor, "GET", route, "", 200)
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Data
	}
	body := func() string {
		return fmt.Sprintf(`{"revision":1,"action":"approve","reason":"Reviewed the record","request_key":%q}`, database.NewUUIDv7Hex())
	}
	queue := func(appeal, payload string) string {
		t.Helper()
		var result struct{ Data guard.MemberAppealRequest }
		w := call(actor, "POST", base(first)+"/"+appeal+"/decision", payload, 202)
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Data.ID) != 64 {
			t.Fatalf("bad decision receipt: %v", err)
		}
		return base(first) + "/" + appeal + "/requests/" + result.Data.ID
	}

	list := call(actor, "GET", base(first), "", 200).Body.String()
	if !strings.Contains(list, ownGroupAppeal) || !strings.Contains(list, "Visible appeal") || !strings.Contains(list, `"linked_telegram":true`) ||
		strings.Contains(list, crossGroupAppeal) || strings.Contains(list, otherTenantAppeal) || strings.Contains(list, draft) ||
		strings.Contains(list, "internal-file-id") {
		t.Fatal("incorrect list accessibility")
	}
	legacyList := call(legacy, "GET", base(first), "", 200).Body.String()
	if !strings.Contains(legacyList, `"linked_telegram":false`) {
		t.Fatal("synthetic administrator was identified as linked")
	}
	call(legacy, "POST", base(first)+"/"+ownGroupAppeal+"/decision", body(), 403)
	call(actor, "POST", base(first)+"/"+own+"/decision", body(), 403)
	call(actor, "GET", base(outside), "", 404)
	call(other, "GET", base(outside), "", 503)
	call(actor, "GET", base(first)+"/"+crossGroupAppeal+"/files/0/0", "", 404)
	call(actor, "GET", base(first)+"/"+otherTenantAppeal+"/files/0/0", "", 404)
	call(actor, "GET", base(first)+"/"+draft+"/files/0/0", "", 404)
	if fileRequests != 0 {
		t.Fatal("a forbidden attachment reached Telegram")
	}
	download := call(actor, "GET", base(first)+"/"+ownGroupAppeal+"/files/0/0", "", 200)
	if download.Body.String() != attachment || fileRequests != 2 ||
		!strings.HasPrefix(download.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatal("attachment was not served as a private download")
	}

	in := body()
	receipt := queue(ownGroupAppeal, in)
	if receipt != queue(ownGroupAppeal, in) || readReceipt(receipt).Status != "pending" || len(ops.unbanned) != 0 {
		t.Fatal("decision enqueue was not idempotent")
	}
	ops.rightsDown = true
	service.Appeals().RecoverOnce(ctx)
	if got := readReceipt(receipt); got.AppealStatus != "executing" || len(ops.unbanned) != 0 {
		t.Fatalf("unknown Telegram rights produced a false success: %+v", got)
	}
	ops.rightsDown = false
	exec("UPDATE moderation_appeals SET retry_at=CURRENT_TIMESTAMP WHERE tenant_id=? AND id=?", legacy.TenantID, ownGroupAppeal)
	service.Appeals().RecoverOnce(ctx)
	if got := readReceipt(receipt); got.Status != "done" || got.AppealStatus != "approved" ||
		len(ops.unbanned) != 1 || ops.unbanned[0] != 90 {
		t.Fatalf("valid appeal did not unban its applicant: %+v %v", got, ops.unbanned)
	}
	if closed := call(actor, "GET", base(first)+"?resolved=true", "", 200).Body.String(); !strings.Contains(closed, ownGroupAppeal) {
		t.Fatal("closed view is missing the approved appeal")
	}
	denied := queue(revoked, body())
	exec("UPDATE tenant_members SET role='analyst' WHERE tenant_id=? AND user_id=?", actor.TenantID, actor.ActorID)
	service.Appeals().RecoverOnce(ctx)
	if got := readReceipt(denied); got.Status != "failed" || len(ops.unbanned) != 1 {
		t.Fatalf("queued decision ignored a revoked role: %+v", got)
	}
	exec("UPDATE tenant_members SET role='tenant_owner' WHERE tenant_id=? AND user_id=?", actor.TenantID, actor.ActorID)
	denied = queue(telegramRevoked, body())
	ops.canBan = false
	service.Appeals().RecoverOnce(ctx)
	if got := readReceipt(denied); got.Status != "failed" || len(ops.unbanned) != 1 {
		t.Fatalf("queued decision ignored Telegram revocation: %+v", got)
	}
	rejected := queue(telegramRevoked, strings.Replace(body(), `"approve"`, `"reject"`, 1))
	more := queue(revoked, strings.Replace(body(), `"approve"`, `"more"`, 1))
	service.Appeals().RecoverOnce(ctx)
	if got := readReceipt(rejected); got.Status != "done" || got.AppealStatus != "rejected" || len(ops.unbanned) != 1 {
		t.Fatalf("group reviewer failed to reject an appeal: %+v", got)
	}
	if got := readReceipt(more); got.Status != "done" || got.AppealStatus != "need_info" {
		t.Fatalf("group reviewer failed to request more information: %+v", got)
	}
	var outsideStatus string
	if err := raw.QueryRowContext(ctx, "SELECT status FROM moderation_appeal_requests WHERE id=?", oldRequest).Scan(&outsideStatus); err != nil || outsideStatus != "pending" {
		t.Fatalf("original worker touched another tenant's queue: %q %v", outsideStatus, err)
	}
}
