// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/breakglass"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLBreakGlassHTTP(t *testing.T) {
	ctx := t.Context()
	db := isolatedMySQLWikiStore(t).DB
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = "support-" + database.NewUUIDv7Hex()
	if _, err = runner.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	pdb := database.NewPlatformDB(db)
	repo := tenantstore.NewRepository(pdb)
	ident := identity.NewService(pdb, database.DialectMySQL)
	archive := knowledgearchive.NewStore(pdb.Scoped(), database.DialectMySQL)
	now := time.Now()
	support := breakglass.New(pdb, database.DialectMySQL, func() time.Time { return now })
	s := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), ControlPlane: true, Identity: ident, TenantRepo: repo, BreakGlass: support, Logger: webTestLogger()})
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := db.ExecContext(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	session := func(p identity.Principal) *identity.SessionTokens {
		t.Helper()
		sess, e := ident.IssueSessionForPrincipal(ctx, p, "192.0.2.42", "synthetic")
		if e != nil {
			t.Fatal(e)
		}
		return sess
	}
	principal, err := ident.SetupLocalAdmin(ctx, "support_platform", "Platform", "Synthetic!Pass123")
	if err != nil {
		t.Fatal(err)
	}
	platform := session(*principal)
	account := func(name, tid, role string) *identity.SessionTokens {
		t.Helper()
		uid := database.NewUUIDv7Hex()
		exec("INSERT INTO platform_users(id,username,display_name,status,locale,timezone,is_platform_owner) VALUES(?,?,?,'active','en-US','UTC',FALSE)", uid, name, name)
		exec("INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')", tid, uid, role)
		return session(identity.Principal{UserID: uid, Username: name, TenantID: tid, Roles: []string{role}})
	}
	op := account("operator_one", tenant.DefaultTenantID, tenant.RoleCommunityMember)
	otherOp := account("operator_two", tenant.DefaultTenantID, tenant.RoleCommunityMember)
	type fixture struct {
		owner   *identity.SessionTokens
		chat    *tenant.ManagedChat
		context tenant.Context
	}
	seed := func(name string, chatID int64, text string) fixture {
		t.Helper()
		o, c, e := repo.CreateTenant(ctx, name, name, "en-US", "UTC")
		if e != nil {
			t.Fatal(e)
		}
		owner := account(name+"_owner", o.ID, tenant.RoleTenantOwner)
		tc := tenant.Context{TenantID: o.ID, CommunityID: c.ID, ActorID: owner.Principal.UserID, Roles: []string{tenant.RoleTenantOwner}}
		scoped := tenant.WithContext(ctx, tc)
		asset, e := repo.BindManagedChat(scoped, c.ID, chatID, tenant.ChatTypeChannel, name, "")
		if e != nil {
			t.Fatal(e)
		}
		if _, e = archive.SetEnabled(scoped, *asset, true); e != nil {
			t.Fatal(e)
		}
		if e = archive.Apply(scoped, *asset, 1, []knowledgearchive.Mutation{{ProtectionKnown: true, MessageID: 91, PublishedAt: now.Unix() + 1, Text: text}}); e != nil {
			t.Fatal(e)
		}
		return fixture{owner, asset, tc}
	}
	const firstText = "synthetic-A-exact-91"
	const otherText = "synthetic-B-never-return"
	a, b := seed("supporta", -100001000001, firstText), seed("supportb", -100001000002, otherText)
	admin := account("supporta_admin", a.context.TenantID, tenant.RoleTenantAdmin)
	const ops = "/api/v1/admin/break-glass"
	const owners = "/api/v1/team/break-glass"
	request := func(method, path string, who *identity.SessionTokens, body any, want int) json.RawMessage {
		t.Helper()
		var raw []byte
		if body != nil {
			raw, err = json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequest(method, "https://console.test"+path, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "https://console.test")
		r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: who.AccessToken})
		r.Header.Set("X-CSRF-Token", who.CSRFToken)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s as %s got %d/%s, want %d", method, path, who.Principal.Username, w.Code, w.Body.String(), want)
		}
		if (w.Code != 200 || !strings.HasSuffix(path, "/read")) && strings.Contains(w.Body.String(), firstText) || strings.Contains(w.Body.String(), otherText) {
			t.Fatal("resource outside the requested scope appeared in response")
		}
		if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatal("private response cacheable")
		}
		var env struct{ Data json.RawMessage }
		if e := json.Unmarshal(w.Body.Bytes(), &env); e != nil {
			t.Fatal(e)
		}
		return env.Data
	}
	assign := func(who *identity.SessionTokens, name string, on bool, want int) {
		t.Helper()
		request("POST", ops+"/operators", who, map[string]any{"username": name, "enabled": on}, want)
	}
	assign(a.owner, "operator_one", true, 403)
	assign(platform, "operator_one", true, 200)
	assign(platform, "operator_two", true, 200)
	scope := breakglass.Scope{Tenant: a.context.TenantID, Community: a.context.CommunityID, Asset: a.chat.ID, Kind: breakglass.Message, MessageID: 91}
	ticket := func(v breakglass.Scope) breakglass.Ticket {
		t.Helper()
		data := request("POST", ops+"/tickets", op, breakglass.Request{Scope: v, Reason: "investigate synthetic import", Minutes: 1}, 201)
		var item breakglass.Ticket
		if e := json.Unmarshal(data, &item); e != nil || item.ID == "" || item.ScopeFingerprint == "" {
			t.Fatalf("ticket %s %v", data, e)
		}
		return item
	}
	decide := func(it breakglass.Ticket, who *identity.SessionTokens, action string, want int) {
		t.Helper()
		request("POST", owners+"/tickets/"+it.ID+"/decision", who, map[string]string{"decision": action, "scope_fingerprint": it.ScopeFingerprint}, want)
	}
	read := func(it breakglass.Ticket, who *identity.SessionTokens, override any, want int) json.RawMessage {
		t.Helper()
		return request("POST", ops+"/tickets/"+it.ID+"/read", who, override, want)
	}
	it := ticket(scope)
	if data := request("GET", owners+"/tickets", a.owner, nil, 200); !bytes.Contains(data, []byte(it.ID)) {
		t.Fatal("source owner cannot see the pending ticket")
	}
	if data := request("GET", owners+"/tickets", b.owner, nil, 200); bytes.Contains(data, []byte(it.ID)) {
		t.Fatal("foreign owner can see the ticket")
	}
	type auditHead struct {
		count int
		hash  string
	}
	readHead := func() auditHead {
		t.Helper()
		var head auditHead
		if err := db.QueryRowContext(ctx, `SELECT event_count,head_hash FROM break_glass_decisions WHERE tenant_id=? AND ticket_id=?`, a.context.TenantID, it.ID).
			Scan(&head.count, &head.hash); err != nil {
			t.Fatal(err)
		}
		return head
	}
	before := readHead()
	read(it, b.owner, nil, 404)
	if after := readHead(); after != before {
		t.Fatal("ordinary tenant changed the audit chain of another tenant's ticket")
	}
	read(it, op, nil, 404)
	decide(it, b.owner, "approve", 404)
	decide(it, admin, "approve", 404)
	mismatch := it
	mismatch.ScopeFingerprint = "stale"
	decide(mismatch, a.owner, "approve", 409)
	decide(it, a.owner, "approve", 200)
	read(it, otherOp, nil, 404)
	read(it, platform, nil, 404)
	read(it, op, map[string]any{"asset_id": b.chat.ID}, 400)
	if data := read(it, op, nil, 200); !bytes.Contains(data, []byte(firstText)) {
		t.Fatal("approved exact message was not returned")
	}
	exec("CREATE TRIGGER fixture_audit_failure BEFORE INSERT ON break_glass_audit FOR EACH ROW BEGIN IF NEW.event_name='read' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic receipt failure'; END IF; END")
	read(it, op, nil, 503)
	exec("DROP TRIGGER fixture_audit_failure")
	decide(it, a.owner, "revoke", 200)
	read(it, op, nil, 404)
	data := request("GET", owners+"/tickets/"+it.ID+"/audit", a.owner, nil, 200)
	var audit breakglass.History
	if e := json.Unmarshal(data, &audit); e != nil || audit.Total != 12 || len(audit.Head) != 64 {
		t.Fatalf("audit count/head: %d %q %v", audit.Total, audit.Head, e)
	}
	for _, code := range []string{"not_assigned", "not_source_owner", "scope_unconfirmed", "scope_override", "archive_message", "revoked"} {
		if !bytes.Contains(data, []byte(code)) {
			t.Fatal("missing audit outcome", code)
		}
	}
	for _, q := range []string{"UPDATE break_glass_tickets SET reason='changed' WHERE id=?", "UPDATE break_glass_audit SET result_code='changed' WHERE chain_id=(SELECT chain_id FROM break_glass_tickets WHERE id=?)", "DELETE FROM break_glass_audit WHERE chain_id=(SELECT chain_id FROM break_glass_tickets WHERE id=?)"} {
		if _, err = db.ExecContext(ctx, q, it.ID); err == nil {
			t.Fatal("mutable support record", q)
		}
	}
	bad := scope
	bad.Asset = b.chat.ID
	decide(ticket(bad), a.owner, "approve", 404)
	edit := ticket(scope)
	decide(edit, a.owner, "approve", 200)
	if err = archive.Apply(tenant.WithContext(ctx, a.context), *a.chat, 2, []knowledgearchive.Mutation{{MessageID: 91, ProtectionKnown: true, PublishedAt: now.Unix() + 1, Text: "synthetic-replaced"}}); err != nil {
		t.Fatal(err)
	}
	read(edit, op, nil, 404)
	diag := scope
	diag.Kind = breakglass.Diagnostic
	diag.MessageID = 0
	expires := ticket(diag)
	decide(expires, a.owner, "approve", 200)
	result := read(expires, op, nil, 200)
	if !bytes.Contains(result, []byte("chat_type")) || bytes.Contains(result, []byte("message_id")) || bytes.Contains(result, []byte("content")) {
		t.Fatalf("invalid diagnostic projection %s", result)
	}
	now = now.Add(61 * time.Second)
	read(expires, op, nil, 410)
	revoked := ticket(diag)
	decide(revoked, a.owner, "approve", 200)
	assign(platform, "operator_one", false, 200)
	read(revoked, op, nil, 404)
	assign(platform, "operator_one", true, 200)
	read(revoked, op, nil, 404)
	transferred := ticket(diag)
	decide(transferred, a.owner, "approve", 200)
	exec("UPDATE tenant_members SET role='tenant_admin' WHERE tenant_id=? AND user_id=?", a.context.TenantID, a.owner.Principal.UserID)
	read(transferred, op, nil, 404)
}
