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
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDistributionAPIChecksBothAssetsBeforeTelegram(t *testing.T) {
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	_, err = raw.Exec(`CREATE TABLE tenants(id TEXT,status TEXT);INSERT INTO tenants VALUES('a','active'),('b','active');
 CREATE TABLE communities(id TEXT,tenant_id TEXT,locale TEXT,slug TEXT DEFAULT '',name TEXT DEFAULT '',telegram_admin_sync_policy TEXT DEFAULT 'off');
 INSERT INTO communities(id,tenant_id,locale) VALUES('c','a','en-US'),('other','b','en-US');
 CREATE TABLE team_community_grants(tenant_id TEXT,community_id TEXT,user_id TEXT);
 INSERT INTO team_community_grants VALUES('a','c','u');
 CREATE TABLE tenant_userbots(id TEXT,tenant_id TEXT,owner_id TEXT,telegram_user_id INTEGER,state TEXT);
 CREATE TABLE platform_users(id TEXT,status TEXT);
 CREATE TABLE tenant_members(tenant_id TEXT,user_id TEXT,status TEXT,role TEXT);
 CREATE TABLE user_identities(user_id TEXT,provider TEXT,subject TEXT);
 INSERT INTO tenant_userbots VALUES('collector','a','u',777,'ready'),('foreign-collector','b','v',666,'ready');
 INSERT INTO platform_users VALUES('u','active'),('v','active');
 INSERT INTO tenant_members VALUES('a','u','active','tenant_owner'),('b','v','active','tenant_owner');
 INSERT INTO user_identities VALUES('u','telegram_oidc','777'),('v','telegram_oidc','666');
 CREATE TABLE forward_smart_policies(rule_id TEXT PRIMARY KEY,tenant_id TEXT,policy_json TEXT);
 CREATE TABLE managed_chats(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,telegram_chat_id INTEGER,chat_type TEXT,title TEXT,username TEXT,enabled INTEGER);
 INSERT INTO managed_chats VALUES('src','a','c',-1001,'channel','source','',TRUE),('dst','a','c',-1002,'channel','target','',TRUE),('foreign','b','other',-1003,'channel','foreign','',TRUE);
 INSERT INTO managed_chats VALUES('preview-src','a','c',-1001234567890,'channel','preview source','',TRUE);
	 INSERT INTO managed_chats VALUES('preview-dst','a','c',-1009876543210,'channel','preview target','Example_Target',TRUE);
 CREATE TABLE external_source_chats(id TEXT PRIMARY KEY,tenant_id TEXT NOT NULL,community_id TEXT NOT NULL,telegram_chat_id INTEGER,username TEXT,source_ref TEXT,title TEXT DEFAULT '',UNIQUE(tenant_id,community_id,source_ref));
 CREATE TABLE forwarding_rules(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,source_asset TEXT,external_source TEXT,source_userbot TEXT,source_edge TEXT,target_asset TEXT,mode TEXT,sync_edits BOOLEAN,delete_policy TEXT,enabled BOOLEAN,enabled_since INTEGER,revision INTEGER,created_by TEXT,updated_by TEXT,filters_json TEXT,replaced_by TEXT NOT NULL DEFAULT '',mutation_tail INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE forward_message_mappings(tenant_id TEXT,community_id TEXT,rule_id TEXT,bot_id INTEGER,target_chat_id INTEGER,target_message_id INTEGER,applied_hash TEXT,sync_status TEXT,reason_code TEXT,review_id TEXT,lease_id TEXT,media_asset TEXT,due_at INTEGER,updated_at INTEGER,mutation_seq INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE forward_delivery_reviews(id TEXT PRIMARY KEY,tenant_id TEXT NOT NULL,community_id TEXT NOT NULL,rule_id TEXT NOT NULL REFERENCES forwarding_rules(id) ON DELETE CASCADE,rule_revision INTEGER NOT NULL,delivery_hash TEXT NOT NULL,state TEXT NOT NULL,item_count INTEGER NOT NULL,preview_json TEXT NOT NULL,created_at INTEGER NOT NULL,decided_at INTEGER NOT NULL DEFAULT 0,reviewer_id TEXT NOT NULL DEFAULT '');
 CREATE TABLE forward_reconciliation(rule_id TEXT NOT NULL,tenant_id TEXT,community_id TEXT,bot_id INTEGER,pts INTEGER DEFAULT 0,status TEXT DEFAULT '',checked_at INTEGER DEFAULT 0,due_at INTEGER DEFAULT 0,earliest_at INTEGER DEFAULT 0,lease_id TEXT DEFAULT '',lease_until INTEGER DEFAULT 0,side TEXT NOT NULL DEFAULT 'source',backfill_pts INTEGER NOT NULL DEFAULT 0,backfill_top_id INTEGER NOT NULL DEFAULT 0,backfill_before_id INTEGER NOT NULL DEFAULT 0,backfill_through_id INTEGER NOT NULL DEFAULT 0,backfill_mappings BOOLEAN NOT NULL DEFAULT FALSE,wake_revision INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(rule_id,side));`)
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
	req := func(community, role, method, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		tc := tenant.Context{TenantID: "a", ActorID: "u", Roles: []string{tenant.RoleCommunityMember}, CommunityRoles: map[string]string{community: role}}
		r = r.WithContext(ContextWithUser(tenant.WithContext(r.Context(), tc), WebUIUser{UserID: "u"}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %d %s", method, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	payload := `{"source_asset":"src","target_asset":"dst","mode":"copy","sync_edits":true,"delete_policy":"mark","enabled":true}`
	url += "/preview"
	sample := `{"mode":"copy","filters":{"keywords":["release"],"blacklist":["ads"]},"samples":[{"text":"Release ADS","kind":"text"}]}`
	req("other", tenant.RoleOperator, "POST", sample, 403)
	req("c", tenant.RoleAnalyst, "POST", sample, 403)
	if body := req("c", tenant.RoleOperator, "POST", sample, 200); !strings.Contains(body, `"reason":"filter_keywords"`) {
		t.Fatalf("preview did not apply the rule: %s", body)
	}
	invalid := `{"mode":"copy","filters":{"patterns":["["]},"samples":[{"text":"Release","kind":"text"}]}`
	req("c", tenant.RoleOperator, "POST", invalid, 400)
	publication := `{"mode":"copy","filters":{"replacements":[{"pattern":"draft","replacement":"ready"}],"footer":"Footer","source_link":true,"require_review":true},"source_asset":"preview-src","samples":[{"text":"Release draft","kind":"text","message_id":17}]}`
	if body := req("c", tenant.RoleOperator, "POST", publication, 200); !strings.Contains(body, `"output":["Release ready\n\nFooter\nhttps://t.me/c/1234567890/17"]`) || !strings.Contains(body, `"review_required":true`) {
		t.Fatalf("preview did not produce the final text: %s", body)
	}
	req("c", tenant.RoleOperator, "POST", strings.Replace(publication, "preview-src", "foreign", 1), 404)
	richFooter := `{"mode":"copy","filters":{"footer":"[Source]({source_link}) @{target_channel}"},"source_asset":"preview-src","target_asset":"preview-dst","samples":[{"text":"Release","kind":"text","message_id":17}]}`
	if body := req("c", tenant.RoleOperator, "POST", richFooter, 200); !strings.Contains(body, `"output":["Release\n\nSource @Example_Target"]`) ||
		!strings.Contains(body, `"output_entities":[[{"type":"text_link","offset":9,"length":6,"url":"https://t.me/c/1234567890/17"`) {
		t.Fatalf("preview did not return the rendered links and destination: %s", body)
	}
	req("c", tenant.RoleOperator, "POST", strings.Replace(richFooter, "preview-dst", "foreign", 1), 404)
	var draftWrites int
	if err := raw.QueryRow("SELECT COUNT(*) FROM forwarding_rules").Scan(&draftWrites); err != nil || draftWrites != 0 || checks != 0 {
		t.Fatalf("preview changed a rule or contacted Telegram: %d %d %v", draftWrites, checks, err)
	}
	url = strings.TrimSuffix(url, "/preview")
	req("other", tenant.RoleOperator, "GET", "", 403)
	req("c", tenant.RoleAnalyst, "POST", payload, 403)
	req("c", tenant.RoleOperator, "POST", strings.Replace(payload, "dst", "foreign", 1), 404)
	if checks != 0 {
		t.Fatal("checked Telegram before tenant ownership")
	}
	created := strings.TrimSuffix(payload, "}") + `,"filters":{"keywords":["release"]}}`
	req("c", tenant.RoleOperator, "POST", created, 201)
	if checks != 1 {
		t.Fatal("missing live verification")
	}
	req("c", tenant.RoleOperator, "GET", "", 200)
	work, err := s.deps.Distribution.ClaimReconciliation(t.Context(), 81, distribution.ReconcileSource)
	if err != nil || work == nil {
		t.Fatalf("reconciliation work missing: %+v %v", work, err)
	}
	if work.Rule.Filters == nil || len(work.Rule.Filters.Keywords) != 1 || work.Rule.Filters.Keywords[0] != "release" {
		t.Fatalf("stored filter set %+v", work.Rule.Filters)
	}
	if err := s.deps.Distribution.FinishReconciliation(t.Context(), *work, distribution.ReconciliationResult{
		State: distribution.ReconciliationCurrent, PTS: 100, Delay: 5 * time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	url += "/" + work.Rule.ID + "/reconcile"
	req("other", tenant.RoleOperator, "POST", "", 403)
	req("c", tenant.RoleAnalyst, "POST", "", 403)
	req("c", tenant.RoleOperator, "POST", "", 200)
	if checks != 1 {
		t.Fatal("the manual action should only schedule the authorized background check")
	}

	url = "/api/v1/communities/c/forwarding/rules"
	s.deps.HostedUserBots = new(userbotpool.Store)
	resolutions, targetChecks := 0, 0
	s.deps.ResolveDistributionSource = func(_ context.Context, name string) (distribution.ExternalSource, error) {
		resolutions++
		if name != "publicfixture" {
			t.Fatalf("incorrect normalized public source %s", name)
		}
		return distribution.ExternalSource{ChatID: -1001234567891, Username: name, Title: "Fixture"}, nil
	}
	s.deps.CheckDistributionTarget = func(_ context.Context, target int64) error {
		targetChecks++
		if target != -1002 {
			t.Fatalf("incorrect managed target %d", target)
		}
		return nil
	}
	ext := `{"external_source":{"username":"https://t.me/PublicFixture","userbot_id":"collector"},"target_asset":"dst","mode":"copy","sync_edits":true,"delete_policy":"mark","enabled":true}`
	req("c", tenant.RoleOperator, "POST", strings.Replace(ext, "dst", "foreign", 1), 404)
	req("c", tenant.RoleOperator, "POST", strings.Replace(ext, `:"collector"`, `:"foreign-collector"`, 1), 404)
	req("c", tenant.RoleOperator, "POST", strings.Replace(ext, "https://t.me/PublicFixture", "https://t.me/+private", 1), 400)
	if resolutions != 0 || targetChecks != 0 {
		t.Fatal("ineligible public rules reached Telegram")
	}
	req("c", tenant.RoleOperator, "POST", ext, 201)
	if resolutions != 1 || targetChecks != 1 || checks != 1 {
		t.Fatal("public route did not use only public identity and target rights")
	}
	var sources, assets int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM external_source_chats WHERE tenant_id='a' AND telegram_chat_id=-1001234567891`).Scan(&sources); err != nil || sources != 1 {
		t.Fatalf("public source was not registered: %d %v", sources, err)
	}
	if err := raw.QueryRow(`SELECT COUNT(*) FROM managed_chats WHERE telegram_chat_id=-1001234567891`).Scan(&assets); err != nil || assets != 0 {
		t.Fatalf("public source claimed managed asset ownership: %d %v", assets, err)
	}

	if _, err := raw.Exec(`INSERT INTO managed_chats VALUES('native-dst','a','c',-1004,'channel','private destination','',TRUE)`); err != nil {
		t.Fatal(err)
	}
	s.deps.CheckDistributionTarget = func(_ context.Context, target int64) error {
		if target != -1004 {
			t.Fatalf("native rule reached an unrelated Bot target: %d", target)
		}
		return nil
	}
	allow, nativeChecks := false, 0
	s.deps.CheckNativeCollectorTarget = func(_ context.Context, target, user int64) error {
		nativeChecks++
		if target != -1004 || user != 777 {
			t.Fatalf("native rule checked unbound destination or account: %d %d", target, user)
		}
		if !allow {
			return botingress.ErrNativeCollectorRights
		}
		return nil
	}
	native := strings.NewReplacer(`"dst"`, `"native-dst"`, `"copy"`, `"native"`).Replace(ext)
	req("c", tenant.RoleOperator, "POST", native, 409)
	var enabled int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM forwarding_rules WHERE tenant_id='a' AND mode='native'`).Scan(&enabled); err != nil || enabled != 0 {
		t.Fatalf("unapproved native publisher enabled a rule: %d %v", enabled, err)
	}
	allow = true
	req("c", tenant.RoleOperator, "POST", native, 201)
	if nativeChecks != 2 {
		t.Fatalf("native role checks = %d; want one per enable request", nativeChecks)
	}
	url += "/" + work.Rule.ID
	legacyUpdate := strings.TrimSuffix(payload, "}") + `,"revision":1}`
	req("c", tenant.RoleOperator, "PUT", legacyUpdate, 200)
	var stored string
	if err := raw.QueryRow("SELECT filters_json FROM forwarding_rules WHERE id=?", work.Rule.ID).Scan(&stored); err != nil || stored != `{"keywords":["release"]}` {
		t.Fatalf("legacy update lost filters: %q, %v", stored, err)
	}
	clear := strings.TrimSuffix(payload, "}") + `,"revision":2,"filters":{}}`
	req("c", tenant.RoleOperator, "PUT", clear, 200)
	if err := raw.QueryRow("SELECT filters_json FROM forwarding_rules WHERE id=?", work.Rule.ID).Scan(&stored); err != nil || stored != "{}" {
		t.Fatalf("filters were not cleared explicitly: %q, %v", stored, err)
	}
	withReview := strings.TrimSuffix(payload, "}") + `,"revision":3,"filters":{"require_review":true}}`
	req("c", tenant.RoleOperator, "PUT", withReview, 200)
	review := strings.Repeat("a", 32)
	if _, err := raw.Exec(`INSERT INTO forward_delivery_reviews(id,tenant_id,community_id,rule_id,rule_revision,delivery_hash,state,item_count,preview_json,created_at)
 VALUES(?,'a','c',?,4,'hash','pending',1,'[{"source_message_id":17,"kind":"text","text":"Prepared for review"}]',1)`, review, work.Rule.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO forward_message_mappings(tenant_id,community_id,rule_id,review_id,sync_status,media_asset)
 VALUES('a','c',?,?,'awaiting_review','')`, work.Rule.ID, review); err != nil {
		t.Fatal(err)
	}
	url = "/api/v1/communities/c/forwarding/reviews"
	req("other", tenant.RoleOperator, "GET", "", 403)
	req("c", tenant.RoleAnalyst, "GET", "", 403)
	if body := req("c", tenant.RoleOperator, "GET", "", 200); !strings.Contains(body, "Prepared for review") {
		t.Fatalf("review queue omitted the prepared content: %s", body)
	}
	url += "/" + review + "/decision"
	approve := `{"decision":"approve"}`
	req("other", tenant.RoleOperator, "POST", approve, 403)
	req("c", tenant.RoleAnalyst, "POST", approve, 403)
	req("c", tenant.RoleOperator, "POST", `{"decision":"publish"}`, 400)
	req("c", tenant.RoleOperator, "POST", approve, 200)
	if body := req("c", tenant.RoleOperator, "POST", approve, 409); !strings.Contains(body, "DISTRIBUTION_REVIEW_CHANGED") {
		t.Fatalf("stale decision returned the wrong response: %s", body)
	}
	var state, actor, preview string
	if err := raw.QueryRow("SELECT state,reviewer_id,preview_json FROM forward_delivery_reviews WHERE id=?", review).Scan(&state, &actor, &preview); err != nil ||
		state != "approved" || actor != "u" || preview != "" {
		t.Fatalf("expected one recorded decision and cleared preview: %q %q %q %v", state, actor, preview, err)
	}

	if _, err = raw.Exec(`INSERT INTO tenants VALUES(?,'active')`, tenant.DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	if _, err = raw.Exec(`INSERT INTO communities(id,tenant_id,locale) VALUES(?,?,'en-US')`, tenant.DefaultCommunityID, tenant.DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	if _, err = raw.Exec(`INSERT INTO managed_chats VALUES('original-dst',?,?,-1001234567899,'channel','Original destination','original_target',TRUE)`,
		tenant.DefaultTenantID, tenant.DefaultCommunityID); err != nil {
		t.Fatal(err)
	}
	connected := true
	s.deps.HostedUserBots = nil
	s.deps.OriginalUserBot = func() bool { return connected }
	s.deps.OriginalUserBotTelegramID = func() int64 { return 507 }
	var nativeRights bool
	s.deps.CheckNativeCollectorTarget = func(_ context.Context, target, user int64) error {
		if target != -1001234567899 || user != 507 {
			t.Fatalf("wrong original native publisher: %d %d", target, user)
		}
		if !nativeRights {
			return botingress.ErrNativeCollectorRights
		}
		return nil
	}
	s.deps.Distribution.UseOriginalUserBot(s.deps.OriginalUserBot)
	s.deps.CheckDistributionTarget = func(_ context.Context, target int64) error {
		if target != -1001234567899 {
			t.Fatalf("unexpected original target %d", target)
		}
		return nil
	}
	originalRule := `{"external_source":{"username":"https://t.me/PublicFixture","userbot_id":"` + distribution.OriginalUserBotID + `"},"target_asset":"original-dst","mode":"copy","sync_edits":true,"delete_policy":"mark","enabled":true}`
	url = "/api/v1/communities/c/forwarding/rules"
	req("c", tenant.RoleOperator, "POST", originalRule, 404)

	callOriginal := func(method, body string, status int) string {
		t.Helper()
		endpoint := "/api/v1/communities/" + tenant.DefaultCommunityID + "/forwarding/rules"
		r := httptest.NewRequest(method, endpoint, strings.NewReader(body))
		r = r.WithContext(ContextWithUser(tenant.WithContext(r.Context(), tenant.DefaultSelfHostedContext("admin", "en-US")), WebUIUser{UserID: "admin", IsPlatformOwner: true}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("original route %s returned %d: %s", method, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if out := callOriginal("GET", "", 200); !strings.Contains(out, `"original_userbot_id":"`+distribution.OriginalUserBotID+`"`) || !strings.Contains(out, `"original_native_ready":true`) {
		t.Fatal("original administrator did not see the native forwarding capability", out)
	}
	nativeRule := strings.Replace(originalRule, `"copy"`, `"native"`, 1)
	if out := callOriginal("POST", nativeRule, 409); !strings.Contains(out, "DISTRIBUTION_NATIVE_RIGHTS") {
		t.Fatal("native save did not check the selected UserBot's publishing permission", out)
	}
	connected = false
	callOriginal("POST", originalRule, 409)
	connected = true
	nativeRights = true
	if out := callOriginal("POST", nativeRule, 201); !strings.Contains(out, `"userbot_id":"`+distribution.OriginalUserBotID+`"`) || !strings.Contains(out, `"mode":"native"`) {
		t.Fatal("native rule did not reuse the original collector", out)
	}
}
