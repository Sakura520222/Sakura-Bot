// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"database/sql"
	"fmt"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestManagedGuardTenantRolesAndLiveRights(t *testing.T) {
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	_, err = raw.Exec(`CREATE TABLE managed_chats (tenant_id TEXT,community_id TEXT,id TEXT,telegram_chat_id INTEGER,chat_type TEXT,title TEXT,username TEXT,enabled INTEGER);
    INSERT INTO managed_chats VALUES ('a','c','asset',-100111,'supergroup','test','',TRUE);
    CREATE TABLE tenants(id TEXT,status TEXT); INSERT INTO tenants VALUES ('a','active');
    CREATE TABLE guard_subject_blocks(tenant_id TEXT,user_id INTEGER,PRIMARY KEY(tenant_id,user_id));
CREATE TABLE guard_chat_exemptions(tenant_id TEXT,chat_id INTEGER,user_id INTEGER,PRIMARY KEY(tenant_id,chat_id,user_id));
CREATE TABLE guard_legacy_namespaces(tenant_id TEXT PRIMARY KEY);
CREATE TABLE managed_guard_policies(tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,mode TEXT,revision INTEGER,enabled_since INTEGER,rules_json TEXT);
    CREATE TABLE managed_guard_cases(tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,status TEXT,updated_at INTEGER);
    CREATE TABLE managed_guard_audit(tenant_id TEXT,community_id TEXT,managed_chat_id TEXT,id TEXT,actor TEXT,event TEXT,case_id TEXT,policy_revision INTEGER,occurred_at INTEGER);`)
	if err != nil {
		t.Fatal(err)
	}
	var rights bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot99:fixture/getChatMember" {
			t.Error("unexpected method")
		}
		fmt.Fprintf(w, `{"ok":true,"result":{"status":"administrator","user":{"id":99,"is_bot":true},"can_delete_messages":%t}}`, rights)
	}))
	defer upstream.Close()
	db := database.NewPlatformDB(raw)
	s := &Server{tenantRepo: tenantstore.NewRepository(db), deps: Deps{Config: newTestConfigWithEnv(t, "TELEGRAM_BOT_TOKEN=99:fixture\n"), ManagedGuard: managedguard.New(db.Scoped(), database.DialectSQLite), DirectBotAPI: tg.NewDirectBotAPI(tg.WithDirectBaseURL(upstream.URL)), WebhookQueue: &fakeWebhookQueue{}}}
	mux := http.NewServeMux()
	s.registerManagedGuard(mux)
	path := "/api/v1/communities/c/managed-chats/asset/guard"
	req := func(tc tenant.Context, method, url, body string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		tc.ActorID = "operator"
		r = r.WithContext(ContextWithUser(tenant.WithContext(r.Context(), tc), WebUIUser{UserID: "operator"}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: got %d want %d %s", method, w.Code, want, w.Body.String())
		}
	}
	owner := tenant.Context{TenantID: "a", Roles: []string{tenant.RoleTenantOwner}}
	groupRole := func(c, role string) tenant.Context {
		return tenant.Context{TenantID: "a", Roles: []string{tenant.RoleCommunityMember}, CommunityRoles: map[string]string{c: role}}
	}
	payload := `{"mode":"delete","revision":0,"rules":[{"id":"a","target":"message","kind":"keyword","value":"spam","action":"delete"}]}`
	req(owner, "GET", path, "", 200)
	req(tenant.Context{TenantID: "other", Roles: owner.Roles}, "GET", path, "", 404)
	req(groupRole("different", tenant.RoleCommunityAdmin), "GET", path, "", 403)
	req(groupRole("c", tenant.RoleModerator), "GET", path, "", 200)
	req(groupRole("c", tenant.RoleModerator), "PUT", path, payload, 403)
	req(owner, "PUT", path, payload, 409)
	rights = true
	req(groupRole("c", tenant.RoleCommunityAdmin), "PUT", path, payload, 200)
	req(owner, "PUT", path, payload, 409)
	req(owner, "PUT", path, strings.Replace(payload, `"action":"delete"`, `"action":"ban"`, 1), 400)
	req(groupRole("c", tenant.RoleModerator), "GET", path+"/audit", "", 200)
}
