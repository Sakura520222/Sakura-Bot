// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLTenantAnalyticsScopeAndMetrics(t *testing.T) {
	testMySQLTenantAnalytics(t, true)
}

func TestMySQLTenantAnalyticsWithoutLegacySummaries(t *testing.T) {
	testMySQLTenantAnalytics(t, false)
}

func testMySQLTenantAnalytics(t *testing.T, withLegacy bool) {
	t.Helper()
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := raw.ExecContext(ctx, query, args...)
		must(err)
	}
	migrations := tenantstore.P0Migrations()
	baseline := migrations
	if withLegacy {
		exec(`CREATE TABLE summaries (id BIGINT AUTO_INCREMENT PRIMARY KEY,
			channel_id VARCHAR(255) NOT NULL, created_at DATETIME NOT NULL) ENGINE=InnoDB`)
		baseline = nil
		for _, migration := range migrations {
			if migration.Version < 66 {
				baseline = append(baseline, migration)
			}
		}
	}
	runner, err := database.NewMigrationRunner(baseline...)
	must(err)
	runner.LockName = "analytics-" + database.NewUUIDv7Hex()
	_, err = runner.Apply(ctx, raw)
	must(err)
	pdb := database.NewPlatformDB(raw)
	identityService := identity.NewService(pdb, database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	a, first, err := repo.CreateTenant(ctx, "analytics-a", "A", "en-US", "UTC")
	must(err)
	b, foreign, err := repo.CreateTenant(ctx, "analytics-b", "B", "en-US", "UTC")
	must(err)
	second := database.NewUUIDv7Hex()
	exec(`INSERT INTO communities(id,tenant_id,slug,name) VALUES(?,?,'second','Second')`, second, a.ID)
	actor := func(tid, role string) *identity.SessionTokens {
		t.Helper()
		uid := database.NewUUIDv7Hex()
		exec(`INSERT INTO platform_users(id,username,display_name,status) VALUES(?,?,?,'active')`, uid, uid, "Report actor")
		exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')`, tid, uid, role)
		tokens, err := identityService.IssueSessionForPrincipal(ctx, identity.Principal{
			UserID: uid, TenantID: tid, Roles: []string{role},
		}, "192.0.2.3", "analytics fixture")
		must(err)
		return tokens
	}
	owner, other := actor(a.ID, tenant.RoleTenantOwner), actor(b.ID, tenant.RoleTenantOwner)
	limited := actor(a.ID, tenant.RoleCommunityMember)
	exec(`INSERT INTO team_community_grants(tenant_id,user_id,community_id,role) VALUES(?,?,?,'analyst')`,
		a.ID, limited.Principal.UserID, first.ID)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	seed := func(tid, cid, uid string, chatID int64) {
		t.Helper()
		tc := tenant.WithContext(ctx, tenant.Context{TenantID: tid, ActorID: uid, Roles: []string{tenant.RoleTenantOwner}})
		from, err := repo.BindManagedChat(tc, cid, chatID, tenant.ChatTypeChannel, "Source", "")
		must(err)
		to, err := repo.BindManagedChat(tc, cid, chatID-1, tenant.ChatTypeChannel, "Target", "")
		must(err)
		group, err := repo.BindManagedChat(tc, cid, chatID-2, tenant.ChatTypeSupergroup, "Group", "")
		must(err)
		exec(`INSERT INTO private_knowledge_archives(tenant_id,community_id,managed_chat_id,enabled,enabled_since)
			VALUES(?,?,?,TRUE,?)`, tid, cid, from.ID, today.Unix())
		exec(`INSERT INTO private_knowledge_sources(tenant_id,community_id,managed_chat_id,
			telegram_message_id,telegram_pts,revision,published_at,deleted,content)
			VALUES(?,?,?,1,1,1,?,FALSE,'{}'),(?,?,?,2,2,2,?,TRUE,'{}')`,
			tid, cid, from.ID, today.Unix(), tid, cid, from.ID, today.Unix())
		if withLegacy {
			exec(`INSERT INTO summaries(tenant_id,community_id,channel_id,created_at) VALUES(?,?,'fixture',?),(?,?,'fixture',?)`,
				tid, cid, today, tid, cid, today.AddDate(0, 0, -30))
		}
		rule := database.NewUUIDv7Hex()
		exec(`INSERT INTO forwarding_rules(id,tenant_id,community_id,source_asset,target_asset,mode,sync_edits,delete_policy,enabled,
			enabled_since,revision,created_by,updated_by) VALUES(?,?,?,?,?,'copy',TRUE,'mark',TRUE,?,1,?,?)`,
			rule, tid, cid, from.ID, to.ID, today.Unix(), uid, uid)
		exec(`INSERT INTO forward_message_mappings(id,tenant_id,community_id,rule_id,source_chat_id,source_message_id,target_chat_id,
			target_message_id,bot_id,source_time,source_update,desired_json,applied_json,sync_status,updated_at,target_applied_at)
			VALUES(?,?,?,?,?,1,?,50,123,?,1,'{}','{}','synced',?,?),
				(?,?,?,?,?,2,?,0,123,?,2,'{}','{}','pending',?,0)`,
			database.NewUUIDv7Hex(), tid, cid, rule, chatID, to.TelegramChatID, today.Unix(), today.UnixMilli(), today.UnixMilli(),
			database.NewUUIDv7Hex(), tid, cid, rule, chatID, to.TelegramChatID, today.Unix(), today.UnixMilli())
		exec(`INSERT INTO managed_guard_policies(tenant_id,community_id,managed_chat_id,revision,enabled_since,mode,rules_json)
			VALUES(?,?,?,1,?,'delete','{}')`, tid, cid, group.ID, today.Unix())
		exec(`INSERT INTO managed_guard_audit(tenant_id,community_id,managed_chat_id,id,actor,event,case_id,policy_revision,occurred_at)
			VALUES(?,?,?,?,?,'case.deleted','',1,?),(?,?,?,?,?,'case.queued','',1,?)`,
			tid, cid, group.ID, database.NewUUIDv7Hex(), uid, today.Unix(),
			tid, cid, group.ID, database.NewUUIDv7Hex(), uid, today.Unix())
	}
	seed(a.ID, first.ID, owner.Principal.UserID, -1001234500111)
	seed(a.ID, second, owner.Principal.UserID, -1001234500222)
	seed(b.ID, foreign.ID, other.Principal.UserID, -1001234500333)
	var summaryCount int64
	wantIndexes := 3
	if withLegacy {
		lockName := runner.LockName
		runner, err = database.NewMigrationRunner(migrations...)
		must(err)
		runner.LockName = lockName
		_, err = runner.Apply(ctx, raw)
		must(err)
		summaryCount = 1
		wantIndexes++
	} else {
		var summaryTables int
		must(raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables
			WHERE table_schema=DATABASE() AND table_name='summaries'`).Scan(&summaryTables))
		if summaryTables != 0 {
			t.Fatal("a fresh hosted installation unexpectedly has a legacy summaries table")
		}
	}
	var indexes int
	must(raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics
		WHERE table_schema=DATABASE() AND seq_in_index=1
		AND index_name IN ('idx_activity_archive','idx_activity_summaries','idx_activity_forward','idx_activity_guard')`).Scan(&indexes))
	if indexes != wantIndexes {
		t.Fatalf("expected %d analytics indexes, got %d", wantIndexes, indexes)
	}
	if result, err := runner.Apply(ctx, raw); err != nil || len(result.Applied) != 0 {
		t.Fatalf("reapply analytics migrations: %+v, %v", result, err)
	}
	server := New(Deps{TenantRepo: repo, Identity: identityService, Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), ControlPlane: true, Logger: webTestLogger()})
	type response struct {
		Communities []analyticsCommunity `json:"communities"`
		tenantstore.ActivityReport
	}
	read := func(tokens *identity.SessionTokens, query string, status int) response {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "https://console.test/api/v1/analytics"+query, nil)
		if tokens != nil {
			r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: tokens.AccessToken})
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("analytics %q returned %d %s, want %d", query, w.Code, w.Body.String(), status)
		}
		var out struct {
			Data response
		}
		if status == http.StatusOK {
			must(json.Unmarshal(w.Body.Bytes(), &out))
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("tenant analytics may be cached")
			}
		}
		return out.Data
	}
	read(nil, "", http.StatusUnauthorized)
	read(owner, "?days=91", http.StatusBadRequest)
	read(owner, "?community_id="+foreign.ID, http.StatusNotFound)
	read(limited, "?community_id="+second, http.StatusNotFound)
	one := tenantstore.ActivityCounts{ArchivedMessages: 1, Summaries: summaryCount, Delivered: 1, Intercepted: 1}
	two := tenantstore.ActivityCounts{ArchivedMessages: 2, Summaries: 2 * summaryCount, Delivered: 2, Intercepted: 2}
	report := read(owner, "?days=7", http.StatusOK)
	if len(report.Daily) != 7 || report.Daily[0].Date != today.AddDate(0, 0, -6).Format(time.DateOnly) ||
		report.Total != two || report.Daily[6].ActivityCounts != two || len(report.ByCommunity) != 2 {
		t.Fatalf("owner report %+v", report)
	}
	for _, scoped := range []struct {
		report response
		want   string
	}{
		{read(limited, "", http.StatusOK), first.ID},
		{read(other, "", http.StatusOK), foreign.ID},
		{read(owner, "?community_id="+second, http.StatusOK), second},
	} {
		report := scoped.report
		if report.Total != one || len(report.ByCommunity) != 1 || report.ByCommunity[0].CommunityID != scoped.want ||
			report.Daily[len(report.Daily)-1].ActivityCounts != one {
			t.Fatalf("scoped report %+v", report)
		}
	}
	if scoped := read(limited, "", http.StatusOK); len(scoped.Communities) != 1 || scoped.Communities[0].ID != first.ID {
		t.Fatalf("community-only actor received other selectors: %+v", scoped.Communities)
	}
	exec(`DELETE FROM team_community_grants WHERE tenant_id=? AND user_id=? AND community_id=?`,
		a.ID, limited.Principal.UserID, first.ID)
	read(limited, "?community_id="+first.ID, http.StatusNotFound)
	if scoped := read(limited, "", http.StatusOK); len(scoped.Communities) != 0 || scoped.Total != (tenantstore.ActivityCounts{}) {
		t.Fatalf("revoked actor still sees analytics: %+v", scoped)
	}
	if !withLegacy {
		exec(`RENAME TABLE managed_guard_audit TO fixture_missing_guard_audit`)
		read(owner, "", http.StatusInternalServerError)
	}
}
