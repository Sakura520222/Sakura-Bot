// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"database/sql"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDistributionAPIChecksBothAssetsBeforeTelegram(t *testing.T) {
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	_, err = raw.Exec(`CREATE TABLE tenants(id TEXT,status TEXT);INSERT INTO tenants VALUES('a','active'),('b','active');
 CREATE TABLE communities(id TEXT,tenant_id TEXT,locale TEXT);INSERT INTO communities VALUES('c','a','en-US'),('other','b','en-US');
 CREATE TABLE forward_smart_policies(rule_id TEXT PRIMARY KEY,tenant_id TEXT,policy_json TEXT);
 CREATE TABLE managed_chats(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,telegram_chat_id INTEGER,chat_type TEXT,title TEXT,username TEXT,enabled INTEGER);
 INSERT INTO managed_chats VALUES('src','a','c',-1001,'channel','source','',TRUE),('dst','a','c',-1002,'channel','target','',TRUE),('foreign','b','other',-1003,'channel','foreign','',TRUE);
 CREATE TABLE forwarding_rules(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,source_asset TEXT,target_asset TEXT,mode TEXT,sync_edits BOOLEAN,delete_policy TEXT,enabled BOOLEAN,enabled_since INTEGER,revision INTEGER,created_by TEXT,updated_by TEXT);`)
	if err != nil {
		t.Fatal(err)
	}
	db := database.NewPlatformDB(raw)
	checks := 0
	s := Server{tenantRepo: tenantstore.NewRepository(db), deps: Deps{Distribution: distribution.New(db, database.DialectSQLite, func(context.Context, *database.TenantTx) error { return nil }), CheckDistribution: func(_ context.Context, src, dst int64) error {
		if src != -1001 || dst != -1002 {
			t.Fatalf("foreign Bot API request: %d %d", src, dst)
		}
		checks++
		return nil
	}}}
	mux := http.NewServeMux()
	s.registerDistribution(mux)
	url := "/api/v1/communities/c/forwarding/rules"
	req := func(community, role, method, body string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		tc := tenant.Context{TenantID: "a", ActorID: "u", Roles: []string{tenant.RoleCommunityMember}, CommunityRoles: map[string]string{community: role}}
		r = r.WithContext(ContextWithUser(tenant.WithContext(r.Context(), tc), WebUIUser{UserID: "u"}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %d %s", method, w.Code, w.Body.String())
		}
	}
	payload := `{"source_asset":"src","target_asset":"dst","mode":"copy","sync_edits":true,"delete_policy":"mark","enabled":true}`
	req("other", tenant.RoleOperator, "GET", "", 403)
	req("c", tenant.RoleAnalyst, "POST", payload, 403)
	req("c", tenant.RoleOperator, "POST", strings.Replace(payload, "dst", "foreign", 1), 404)
	if checks != 0 {
		t.Fatal("checked Telegram before tenant ownership")
	}
	req("c", tenant.RoleOperator, "POST", payload, 201)
	if checks != 1 {
		t.Fatal("missing live verification")
	}
	req("c", tenant.RoleOperator, "GET", "", 200)
}
