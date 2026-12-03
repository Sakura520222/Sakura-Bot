// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mainbot

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-sql-driver/mysql"
)

// Two independent Web service instances use the normal boot path. A headless
// worker configured with the same occupied HTTP port must still execute the job.
func TestMySQLHostedPlatformRoles(t *testing.T) {
	raw := os.Getenv("MYSQL_TEST_DSN")
	if raw == "" {
		t.Skip("MYSQL_TEST_DSN required")
	}
	mc, e := mysql.ParseDSN(raw)
	if e != nil {
		t.Fatal(e)
	}
	mc.DBName = ""
	mc.ParseTime = true
	admin, e := sql.Open("mysql", mc.FormatDSN())
	if e != nil {
		t.Fatal(e)
	}
	defer admin.Close()
	name := "sakura_role_" + database.NewUUIDv7Hex()
	if _, e = admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" CHARACTER SET utf8mb4"); e != nil {
		t.Fatal(e)
	}
	defer func() {
		if _, e := admin.Exec("DROP DATABASE " + name); e != nil {
			t.Error(e)
		}
	}()
	mc.DBName = name
	rawDB, e := sql.Open("mysql", mc.FormatDSN())
	if e != nil {
		t.Fatal(e)
	}
	defer rawDB.Close()
	db := database.NewPlatformDB(rawDB)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	var finished []chan error
	defer func() {
		cancel()
		for _, ch := range finished {
			select {
			case e := <-ch:
				if e != nil && !errors.Is(e, context.Canceled) {
					t.Error(e)
				}
			case <-time.After(8 * time.Second):
				t.Error("role ignored shutdown")
			}
		}
	}()
	start := func(fn func() error) chan error {
		ch := make(chan error, 1)
		finished = append(finished, ch)
		go func() { ch <- fn() }()
		return ch
	}
	node := func() (*config.Config, string) {
		t.Helper()
		l, e := net.Listen("tcp", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		port := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
		values := fmt.Sprintf("SAKURA_DEPLOY_MODE=saas\nSAKURA_WORKER_MODE=external\nSAKURA_MASTER_KEK=%s\nWEBUI_HOST=127.0.0.1\nWEBUI_PORT=%d\nMYSQL_DATABASE=%s\nMYSQL_USER=%s\nMYSQL_PASSWORD=%s\n", strings.Repeat("12", 32), port, name, mc.User, mc.Passwd)
		if mc.Net == "unix" {
			values += "MYSQL_UNIX_SOCKET=" + mc.Addr + "\n"
		} else {
			host, p, e := net.SplitHostPort(mc.Addr)
			if e != nil {
				t.Fatal(e)
			}
			values += "MYSQL_HOST=" + host + "\nMYSQL_PORT=" + p + "\n"
		}
		dir := t.TempDir()
		path := filepath.Join(dir, ".env")
		if e = os.WriteFile(path, []byte(values), 0600); e != nil {
			t.Fatal(e)
		}
		return config.New(path, filepath.Join(dir, "config.json")), "http://127.0.0.1:" + strconv.Itoa(port)
	}
	web := func() (*config.Config, string) {
		t.Helper()
		cfg, origin := node()
		ch := start(func() error { return RunControlPlane(ctx, cfg) })
		client := http.Client{Timeout: time.Second}
		for ctx.Err() == nil {
			select {
			case e := <-ch:
				ch <- e
				t.Fatal("Web role stopped", e)
			default:
			}
			resp, e := client.Get(origin + "/api/health/live")
			if e == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == 200 {
					return cfg, origin
				}
			}
			time.Sleep(75 * time.Millisecond)
		}
		t.Fatal("Web service was not ready")
		return nil, ""
	}
	cfg, first := web()
	_, second := web()
	t.Run("fresh control plane audit and analytics", func(t *testing.T) {
		exerciseFreshControlPlaneAudit(t, ctx, cfg, rawDB, first, second)
	})
	uid := database.NewUUIDv7Hex()
	tid, cid := tenant.DefaultTenantID, tenant.DefaultCommunityID
	for _, q := range []string{"INSERT INTO platform_users(id,username,display_name) VALUES('" + uid + "','" + uid + "','fixture')", "INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES('" + tid + "','" + uid + "','tenant_owner','active')"} {
		if _, e = rawDB.ExecContext(ctx, q); e != nil {
			t.Fatal(e)
		}
	}
	subject := tenant.WithContext(ctx, tenant.Context{TenantID: tid, CommunityID: cid, ActorID: uid, Roles: []string{tenant.RoleTenantOwner}})
	chat, e := tenantstore.NewRepository(db).BindManagedChat(subject, cid, -1000000000044, tenant.ChatTypeSupergroup, "fixture", "")
	if e != nil {
		t.Fatal(e)
	}
	jobs := automation.New(db, database.DialectMySQL, nil)
	rule, e := jobs.Save(subject, cid, "", 0, true, automation.Definition{Name: "role fixture", Trigger: automation.Manual, Then: []automation.Step{{Kind: "wait", Seconds: 1}}})
	if e != nil {
		t.Fatal(e)
	}
	run, e := jobs.Start(subject, cid, rule.ID, chat.ID, "role-fixture")
	if e != nil {
		t.Fatal(e)
	}
	state := func() string {
		t.Helper()
		var v string
		if e := rawDB.QueryRowContext(ctx, `SELECT state FROM workflow_runs WHERE tenant_id=? AND id=?`, tid, run).Scan(&v); e != nil {
			t.Fatal(e)
		}
		return v
	}
	time.Sleep(1400 * time.Millisecond)
	if v := state(); v != "queued" {
		t.Fatal("Web replica consumed queued work", v)
	}
	ch := start(func() error { return RunPlatformWorker(ctx, cfg) })
	for ctx.Err() == nil {
		select {
		case e := <-ch:
			ch <- e
			t.Fatal("headless worker stopped", e)
		default:
		}
		if state() == "done" {
			t.Run("original Bot discussion lookup runs after ingress", func(t *testing.T) {
				exerciseOriginalDiscussionQueue(t, db, subject)
			})
			return
		}
		time.Sleep(75 * time.Millisecond)
	}
	t.Fatal("headless worker did not complete the queued work")
}

func exerciseFreshControlPlaneAudit(t *testing.T, ctx context.Context, cfg *config.Config, db *sql.DB, first, second string) {
	t.Helper()
	const ownerName, ownerPassword = "roleauditowner", "SyntheticRoleOwner2026!"
	const tenantName, tenantPassword = "roleaudituser", "SyntheticRoleUser2026!"
	const inviteCode = "ROLE-AUDIT-FIXTURE"
	const auditPath = "/api/v1/admin/audit-events"
	passwordPath := filepath.Join(t.TempDir(), "owner-password")
	if err := os.WriteFile(passwordPath, []byte(ownerPassword+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := BootstrapOwner(ctx, cfg, ownerName, passwordPath); err != nil {
		t.Fatal(err)
	}
	var legacySummaries int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.TABLES
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='summaries'`).Scan(&legacySummaries); err != nil || legacySummaries != 0 {
		t.Fatalf("standalone fixture unexpectedly has legacy summaries: %d %v", legacySummaries, err)
	}
	newClient := func() *http.Client {
		t.Helper()
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Client{Jar: jar, Timeout: 5 * time.Second}
	}
	request := func(client *http.Client, origin, method, path, body string, want int) json.RawMessage {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", origin)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		var response struct {
			Code string
			Data json.RawMessage
		}
		if err := json.NewDecoder(resp.Body).Decode(&response); err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s: status %d code %s, want %d: %v", method, path, resp.StatusCode, response.Code, want, err)
		}
		if want < 400 && response.Code != "OK" {
			t.Fatalf("%s %s returned code %s", method, path, response.Code)
		}
		return response.Data
	}
	type principal struct {
		UserID          string `json:"user_id"`
		TenantID        string `json:"tenant_id"`
		IsPlatformOwner bool   `json:"is_platform_owner"`
	}
	login := func(client *http.Client, origin, user, password string) principal {
		t.Helper()
		payload := fmt.Sprintf(`{"username":%q,"password":%q}`, user, password)
		var p principal
		if err := json.Unmarshal(request(client, origin, http.MethodPost, "/api/v1/auth/login", payload, http.StatusOK), &p); err != nil || p.UserID == "" || p.TenantID == "" {
			t.Fatalf("missing identity after password login: %v", err)
		}
		return p
	}
	owner := newClient()
	ownerPrincipal := login(owner, first, ownerName, ownerPassword)
	if !ownerPrincipal.IsPlatformOwner || ownerPrincipal.TenantID != tenant.DefaultTenantID {
		t.Fatal("bootstrapped owner lacks the platform role")
	}
	var ownerSession struct {
		principal
		Authenticated     bool `json:"authenticated"`
		LegacyAdminAccess bool `json:"legacy_admin_access"`
	}
	if err := json.Unmarshal(request(owner, second, http.MethodGet, "/api/v1/auth/session", "", http.StatusOK), &ownerSession); err != nil ||
		!ownerSession.Authenticated || ownerSession.principal != ownerPrincipal || ownerSession.LegacyAdminAccess {
		t.Fatalf("standalone replica did not recognize the owner session or exposed legacy administration: %v", err)
	}
	invite := fmt.Sprintf(`{"code":%q,"max_uses":1,"ttl_hours":1}`, inviteCode)
	request(owner, second, http.MethodPost, "/api/v1/admin/invites", invite, http.StatusCreated)

	member := newClient()
	register := fmt.Sprintf(`{"invite_code":%q,"username":%q,"password":%q,"display_name":"Audit fixture","tenant_name":"Audit fixture","locale":"en-US"}`,
		inviteCode, tenantName, tenantPassword)
	request(member, second, http.MethodPost, "/api/v1/auth/register", register, http.StatusCreated)
	memberPrincipal := login(member, first, tenantName, tenantPassword)
	if memberPrincipal.IsPlatformOwner || memberPrincipal.TenantID == ownerPrincipal.TenantID {
		t.Fatal("invited user did not get an independent ordinary tenant")
	}
	var metrics struct {
		Days        int
		Communities []struct{ ID string }
	}
	if err := json.Unmarshal(request(member, second, http.MethodGet, "/api/v1/analytics", "", http.StatusOK), &metrics); err != nil ||
		metrics.Days != 30 || len(metrics.Communities) != 1 || metrics.Communities[0].ID == "" || metrics.Communities[0].ID == tenant.DefaultCommunityID {
		t.Fatalf("fresh tenant analytics returned the wrong scope: %+v %v", metrics, err)
	}
	if data := request(member, second, http.MethodGet, auditPath, "", http.StatusForbidden); len(data) != 0 {
		t.Fatal("ordinary tenant received platform audit data")
	}

	const tenantOnlyAction = "fixture.tenant_only"
	scoped := tenant.WithContext(ctx, tenant.Context{TenantID: memberPrincipal.TenantID, ActorID: memberPrincipal.UserID})
	if err := audit.AppendTenant(scoped, database.NewPlatformDB(db), audit.Entry{Action: tenantOnlyAction, Actor: memberPrincipal.UserID, Success: true}); err != nil {
		t.Fatal(err)
	}
	var events audit.Page
	if err := json.Unmarshal(request(owner, second, http.MethodGet, auditPath, "", http.StatusOK), &events); err != nil {
		t.Fatal(err)
	}
	wanted := map[string]bool{"auth.login": false, "platform_invite.create": false}
	for _, event := range events.Items {
		if event.Action == tenantOnlyAction {
			t.Fatal("tenant audit event appeared on the platform feed")
		}
		if _, relevant := wanted[event.Action]; !relevant || event.Actor != ownerPrincipal.UserID {
			continue
		}
		if wanted[event.Action] || event.ID == "" || event.CreatedAt.IsZero() || !event.Success {
			t.Fatalf("invalid platform audit event for %s", event.Action)
		}
		var persisted int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE event_id=? AND tenant_id IS NULL
			AND scope='platform' AND actor_id=? AND action=? AND success=TRUE`, event.ID, ownerPrincipal.UserID, event.Action).
			Scan(&persisted); err != nil || persisted != 1 {
			t.Fatalf("platform audit event %s was not stored with platform scope: %d %v", event.Action, persisted, err)
		}
		wanted[event.Action] = true
	}
	for action, seen := range wanted {
		if !seen {
			t.Fatalf("missing platform audit event %s", action)
		}
	}
}
