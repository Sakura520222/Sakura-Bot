// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mainbot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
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
	cfg, _ := web()
	_, _ = web()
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
