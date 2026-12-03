// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	var checked atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot99:fixture/getChatMember" {
			t.Error("unexpected method")
		}
		checked.Add(1)
		var member struct {
			Chat int64 `json:"chat_id"`
			User int64 `json:"user_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&member); err != nil || member.Chat != -100111 {
			t.Errorf("wrong member lookup scope: %+v %v", member, err)
		}
		switch member.User {
		case 9007199254740993:
			fmt.Fprint(w, `{"ok":true,"result":{"status":"member","user":{"id":9007199254740993,"first_name":"Group member","username":"fixture_member"}}}`)
			return
		case 43:
			fmt.Fprint(w, `{"ok":true,"result":{"status":"left","user":{"id":43,"first_name":"Outside member","username":"outside_member"}}}`)
			return
		case 99:
		default:
			t.Errorf("unexpected Telegram user ID %d", member.User)
		}
		fmt.Fprintf(w, `{"ok":true,"result":{"status":"administrator","user":{"id":99,"is_bot":true},"can_delete_messages":%t}}`, rights)
	}))
	defer upstream.Close()
	db := database.NewPlatformDB(raw)
	s := &Server{tenantRepo: tenantstore.NewRepository(db), deps: Deps{Config: newTestConfigWithEnv(t, "TELEGRAM_BOT_TOKEN=99:fixture\n"), ManagedGuard: managedguard.New(db.Scoped(), database.DialectSQLite), DirectBotAPI: tg.NewDirectBotAPI(tg.WithDirectBaseURL(upstream.URL)), WebhookQueue: &fakeWebhookQueue{}}}
	s.deps.BindingBotIdentity = func(context.Context) (int64, string) { return 99, "fixture_bot" }
	mux := http.NewServeMux()
	s.registerManagedGuard(mux)
	path := "/api/v1/communities/c/managed-chats/asset/guard"
	req := func(tc tenant.Context, method, url, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		tc.ActorID = "operator"
		r = r.WithContext(ContextWithUser(tenant.WithContext(r.Context(), tc), WebUIUser{UserID: "operator", CSRFToken: "fixture"}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: got %d want %d %s", method, w.Code, want, w.Body.String())
		}
		return w.Body.String()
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
	members := path + "/members"
	before := checked.Load()
	req(groupRole("different", tenant.RoleModerator), "GET", members+"/43", "", 403)
	req(tenant.Context{TenantID: "other", Roles: owner.Roles}, "GET", members+"/43", "", 404)
	req(owner, "GET", members+"/not-an-id", "", 400)
	req(owner, "GET", members+"?query=fixture_member", "", 409)
	if checked.Load() != before {
		t.Fatal("invalid or unauthorized lookup reached Telegram")
	}
	data := req(groupRole("c", tenant.RoleModerator), "GET", members+"/9007199254740993", "", 200)
	if !strings.Contains(data, `"id":"9007199254740993"`) || !strings.Contains(data, `"username":"fixture_member"`) {
		t.Fatal("member identity was lost", data)
	}
	left := req(owner, "GET", members+"/43", "", 200)
	if !strings.Contains(left, `"status":"left"`) || strings.Contains(left, "outside_member") {
		t.Fatal("profile data was returned for a non-member", left)
	}
	scans := "https://fixture" + path + "/deleted-member-scans"
	before = checked.Load()
	req(tenant.Context{TenantID: "other", Roles: owner.Roles}, "GET", scans, "", 404)
	req(groupRole("different", tenant.RoleModerator), "POST", scans, "", 403)
	req(groupRole("c", tenant.RoleModerator), "GET", scans, "", 403)
	if body := req(owner, "GET", scans, "", 503); !strings.Contains(body, "DELETED_MEMBER_SCAN_DISABLED") {
		t.Fatal("disabled scan endpoint returned the wrong error", body)
	}
	removal := scans + "/00000000000000000000000000000001/removal"
	req(tenant.Context{TenantID: "other", Roles: owner.Roles}, "GET", removal, "", 404)
	req(groupRole("c", tenant.RoleModerator), "POST", removal+"/prepare", "", 403)
	req(owner, "POST", removal+"/confirm", `{"confirm":true}`, 503)
	if checked.Load() != before {
		t.Fatal("disabled or unauthorized scan or removal reached Telegram")
	}
}
