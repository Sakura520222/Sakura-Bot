// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelidentity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLChannelMappingOwnerConfirmation(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = "map-" + database.NewUUIDv7Hex()
	if _, err := runner.Apply(ctx, raw); err != nil {
		t.Fatal(err)
	}
	mgr := &db.Manager{DB: raw}
	if err := mgr.EnsureAuditSchema(ctx); err != nil {
		t.Fatal(err)
	}
	ident := identity.NewService(mgr.PlatformDB(), database.DialectMySQL)
	owner, err := ident.SetupLocalAdmin(ctx, "original_owner", "Owner", "Fixture!Strong123")
	if err != nil {
		t.Fatal(err)
	}
	ownerSession, err := ident.IssueSessionForPrincipal(ctx, *owner, "192.0.2.2", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ident.CreateInviteCode(ctx, "", "OTHER-OWNER", 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	other, err := ident.RegisterWithInvite(ctx, "OTHER-OWNER", "other_owner", "", "Fixture!Strong123", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	repo := tenantstore.NewRepository(mgr.PlatformDB())
	otherCtx := tenant.WithContext(ctx, tenant.Context{TenantID: other.Principal.TenantID, ActorID: other.Principal.UserID, Roles: other.Principal.Roles})
	otherCommunity, err := repo.DefaultCommunityID(otherCtx)
	if err != nil {
		t.Fatal(err)
	}
	seedAsset := func(tid, cid string, chat int64, name string, enabled bool) string {
		t.Helper()
		id := database.NewUUIDv7Hex()
		if _, err := raw.ExecContext(ctx, `INSERT INTO managed_chats(id,tenant_id,community_id,telegram_chat_id,username,enabled) VALUES(?,?,?,?,?,?)`, id, tid, cid, chat, name, enabled); err != nil {
			t.Fatal(err)
		}
		return id
	}
	live := seedAsset(tenant.DefaultTenantID, tenant.DefaultCommunityID, -1000000000345, "fixture_news", true)
	seedAsset(tenant.DefaultTenantID, tenant.DefaultCommunityID, -1000000000346, "fixture_second", true)
	off := seedAsset(tenant.DefaultTenantID, tenant.DefaultCommunityID, -1000000000347, "disabled_secret", false)
	foreign := seedAsset(other.Principal.TenantID, otherCommunity, -1000000000348, "foreign_secret", true)
	seedMapping := func(tid, ref, alias, status string) int64 {
		t.Helper()
		res, err := raw.ExecContext(ctx, `INSERT INTO channel_id_migration_map(tenant_id,legacy_key,username_alias,status) VALUES(?,?,?,?)`, tid, ref, alias, status)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	const secret = "privateInviteFixture"
	first := seedMapping(tenant.DefaultTenantID, "https://t.me/+"+secret, secret, "unresolved")
	seedMapping(tenant.DefaultTenantID, "@Historic_News", "historic_news", "conflict")
	seedMapping(tenant.DefaultTenantID, "@done_fixture", "done_fixture", "identified")
	otherMapping := seedMapping(other.Principal.TenantID, "@foreign_fixture", "foreign_fixture", "conflict")
	const otherPublicID = "5ec0d08c255c4315abba74c75882f21c"
	if _, err := raw.ExecContext(ctx, `INSERT INTO channel_mapping_public_ids(mapping_id,tenant_id,public_id) VALUES(?,?,?)`, otherMapping, other.Principal.TenantID, otherPublicID); err != nil {
		t.Fatal(err)
	}

	s := New(Deps{DB: mgr, Identity: ident, TenantRepo: repo, Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), ControlPlane: true, Logger: webTestLogger()})
	const prefix = "/api/v1/admin/channel-mappings"
	request := func(method, path, token string, body any, want int) json.RawMessage {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, "https://console.test"+path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://console.test")
		if token != "" {
			req.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: token})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: expected %d, got %d: %s", method, path, want, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), secret) || strings.Contains(w.Body.String(), "foreign_secret") || strings.Contains(w.Body.String(), "disabled_secret") {
			t.Fatal("private reference, foreign asset, or disabled asset was exposed")
		}
		var env struct{ Data json.RawMessage }
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		return env.Data
	}
	request("GET", prefix, "", nil, 401)
	request("GET", prefix, other.AccessToken, nil, 403)
	request("GET", prefix+"/assets", other.AccessToken, nil, 403)
	type mappings struct {
		Items []channelidentity.PendingMapping
		More  bool
	}
	getPage := func(cursor string) mappings {
		t.Helper()
		var p mappings
		if err := json.Unmarshal(request("GET", prefix+"?limit=1"+cursor, ownerSession.AccessToken, nil, 200), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	originalCtx := tenant.WithContext(ctx, tenant.Context{TenantID: tenant.DefaultTenantID, ActorID: owner.UserID, Roles: owner.Roles})
	type discovered struct {
		items []channelidentity.PendingMapping
		err   error
	}
	discoveries := make(chan discovered, 2)
	for range 2 {
		go func() {
			items, _, err := channelidentity.Pending(originalCtx, raw, "", 1)
			discoveries <- discovered{items, err}
		}()
	}
	left, right := <-discoveries, <-discoveries
	if left.err != nil || right.err != nil || len(left.items) != 1 || len(right.items) != 1 || left.items[0].ID != right.items[0].ID || !mappingPublicID.MatchString(left.items[0].ID) {
		t.Fatalf("concurrent initial discovery: %+v %+v", left, right)
	}
	page := getPage("")
	if !page.More || len(page.Items) != 1 || page.Items[0].ID != left.items[0].ID || !strings.HasPrefix(page.Items[0].Reference, "#") {
		t.Fatalf("first page: %+v", page)
	}
	version := page.Items[0].Version
	firstPublicID := page.Items[0].ID
	page = getPage("&after=" + firstPublicID)
	if page.More || len(page.Items) != 1 || !mappingPublicID.MatchString(page.Items[0].ID) || page.Items[0].ID == firstPublicID || page.Items[0].Reference != "@historic_news" {
		t.Fatalf("second page: %+v", page)
	}
	secondPublicID := page.Items[0].ID
	request("GET", prefix+"?after="+strconv.FormatInt(first, 10), ownerSession.AccessToken, nil, 400)
	request("GET", prefix+"?after="+otherPublicID, ownerSession.AccessToken, nil, 400)
	var choices struct {
		Items []channelidentity.AssetChoice
		More  bool
	}
	if err := json.Unmarshal(request("GET", prefix+"/assets?q=fixture&limit=1", ownerSession.AccessToken, nil, 200), &choices); err != nil || !choices.More || len(choices.Items) != 1 {
		t.Fatalf("asset choices: %+v %v", choices, err)
	}
	if err := json.Unmarshal(request("GET", prefix+"/assets?q=-1000000000345", ownerSession.AccessToken, nil, 200), &choices); err != nil || choices.More || len(choices.Items) != 1 || choices.Items[0].ID != live {
		t.Fatalf("select asset: %+v %v", choices, err)
	}
	update := func(row, v, asset, token string, status int) {
		t.Helper()
		request("PUT", prefix+"/"+row, token, map[string]string{"version": v, "managed_chat_id": asset}, status)
	}
	update(strconv.FormatInt(first, 10), version, live, ownerSession.AccessToken, 400)
	update(firstPublicID, version, live, other.AccessToken, 403)
	update(otherPublicID, version, live, ownerSession.AccessToken, 409)
	update(firstPublicID, strings.Repeat("0", 64), live, ownerSession.AccessToken, 409)
	update(firstPublicID, version, off, ownerSession.AccessToken, 409)
	update(firstPublicID, version, foreign, ownerSession.AccessToken, 409)
	// Losing either audit write must also roll back the linked status. The
	// same version can be used successfully once both records can be written.
	for _, table := range []string{"system_audit_logs", "audit_events"} {
		if _, err := raw.ExecContext(ctx, `CREATE TRIGGER reject_mapping_audit BEFORE INSERT ON `+table+` FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='audit fixture unavailable'`); err != nil {
			t.Fatal(err)
		}
		update(firstPublicID, version, live, ownerSession.AccessToken, 503)
		if _, err := raw.ExecContext(ctx, `DROP TRIGGER reject_mapping_audit`); err != nil {
			t.Fatal(err)
		}
	}
	update(firstPublicID, version, live, ownerSession.AccessToken, 200)
	update(firstPublicID, version, live, ownerSession.AccessToken, 409)
	var status, source, asset string
	var chat int64
	if err := raw.QueryRowContext(ctx, `SELECT status,source,managed_chat_id,telegram_chat_id FROM channel_id_migration_map WHERE tenant_id=? AND id=?`, tenant.DefaultTenantID, first).Scan(&status, &source, &asset, &chat); err != nil || status != "linked" || source != "owner_confirmed" || asset != live || chat != -1000000000345 {
		t.Fatalf("confirmed mapping: %s %s %s %d %v", status, source, asset, chat, err)
	}
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			results <- channelidentity.Confirm(originalCtx, raw, secondPublicID, page.Items[0].Version, live)
		}()
	}
	e1, e2 := <-results, <-results
	if !(e1 == nil && errors.Is(e2, channelidentity.ErrPendingChanged) || e2 == nil && errors.Is(e1, channelidentity.ErrPendingChanged)) {
		t.Fatalf("concurrent confirmation: %v %v", e1, e2)
	}
	var auditCount, assets int
	if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM system_audit_logs WHERE tenant_id=? AND actor=? AND action='channel_mapping.confirm' AND success=TRUE AND target IN (?,?)`, tenant.DefaultTenantID, owner.UserID, firstPublicID, secondPublicID).Scan(&auditCount); err != nil || auditCount != 2 {
		t.Fatalf("confirmation audit: %d, %v", auditCount, err)
	}
	const auditPath = "/api/v1/team/audit-events"
	auditPayload := request("GET", auditPath, ownerSession.AccessToken, nil, 200)
	var auditPage audit.Page
	if err := json.Unmarshal(auditPayload, &auditPage); err != nil || len(auditPage.Items) != 2 {
		t.Fatalf("tenant confirmation audit: %+v, %v", auditPage.Items, err)
	}
	wantTargets := map[string]bool{firstPublicID: true, secondPublicID: true}
	for _, event := range auditPage.Items {
		if event.Action != "channel_mapping.confirm" || event.Actor != owner.UserID || !event.Success || !wantTargets[event.Target] {
			t.Fatalf("unexpected confirmation audit event: %+v", event)
		}
		delete(wantTargets, event.Target)
	}
	for _, private := range []string{secret, version, live, "-1000000000345"} {
		if bytes.Contains(auditPayload, []byte(private)) {
			t.Fatal("confirmation audit exposed raw mapping parameters")
		}
	}
	if err := json.Unmarshal(request("GET", auditPath, other.AccessToken, nil, 200), &auditPage); err != nil || len(auditPage.Items) != 0 {
		t.Fatalf("another tenant saw confirmation audit events: %+v, %v", auditPage.Items, err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM managed_chats WHERE tenant_id=?`, tenant.DefaultTenantID).Scan(&assets); err != nil || assets != 3 {
		t.Fatalf("confirmation modified assets: %d, %v", assets, err)
	}
	if _, err := raw.ExecContext(ctx, `UPDATE tenant_members SET role=? WHERE tenant_id=? AND user_id=?`, tenant.RoleTenantAdmin, tenant.DefaultTenantID, owner.UserID); err != nil {
		t.Fatal(err)
	}
	request("GET", prefix, ownerSession.AccessToken, nil, 403)
	if err := channelidentity.Confirm(originalCtx, raw, secondPublicID, page.Items[0].Version, live); !errors.Is(err, channelidentity.ErrOwnerRequired) {
		t.Fatalf("revoked owner in stale transaction context: %v", err)
	}
}
