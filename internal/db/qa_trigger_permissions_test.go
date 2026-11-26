package db

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/qaaccount"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/go-sql-driver/mysql"
)

// This test provisions one schema-limited login on a disposable, binlogged
// server. Never use the generic integration DSN to create server accounts.
func TestMySQLQARestrictedTriggerStartup(t *testing.T) {
	dsn := os.Getenv("MYSQL_QA_TRIGGER_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a disposable binlogged local MySQL server")
	}
	cfg, e := mysql.ParseDSN(dsn)
	if e != nil {
		t.Fatal(e)
	}
	host, _, e := net.SplitHostPort(cfg.Addr)
	if e != nil || cfg.Net != "tcp" || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		t.Fatal("expected disposable loopback MySQL")
	}
	cfg.DBName = ""
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	open := func(c *mysql.Config) *sql.DB {
		t.Helper()
		db, e := sql.Open("mysql", c.FormatDSN())
		must(e)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	ctx := t.Context()
	root := open(cfg)
	var binlog, trust bool
	must(root.QueryRowContext(ctx, "SELECT @@GLOBAL.log_bin,@@GLOBAL.log_bin_trust_function_creators").Scan(&binlog, &trust))
	if !binlog || trust {
		t.Fatalf("requires log_bin=1 and log_bin_trust_function_creators=0, got %v/%v", binlog, trust)
	}
	suffix := database.NewUUIDv7Hex()[14:]
	dbname, other := "trigger_db_"+suffix, "trigger_other_"+suffix
	username, password := "qa_app_"+suffix, database.NewUUIDv7Hex()
	exec := func(db *sql.DB, q string) { t.Helper(); _, e := db.ExecContext(ctx, q); must(e) }
	for _, name := range []string{dbname, other} {
		exec(root, "CREATE DATABASE "+name)
		t.Cleanup(func() {
			_, e := root.Exec("DROP DATABASE " + name)
			if e != nil {
				t.Error(e)
			}
		})
	}
	ident := "'" + username + "'@'127.0.0.1'"
	exec(root, "CREATE USER "+ident+" IDENTIFIED BY '"+password+"'")
	t.Cleanup(func() {
		_, e := root.Exec("DROP USER " + ident)
		if e != nil {
			t.Error(e)
		}
	})
	exec(root, "GRANT ALL PRIVILEGES ON "+dbname+".* TO "+ident)
	exec(root, "GRANT TRIGGER ON "+other+".* TO "+ident)
	otherCfg := *cfg
	otherCfg.DBName = other
	otherDB := open(&otherCfg)
	exec(otherDB, "CREATE TABLE usage_quota(id BIGINT)")
	exec(otherDB, "CREATE TRIGGER qa38_0_i AFTER INSERT ON usage_quota FOR EACH ROW SET @qa_probe=1")
	ownCfg := *cfg
	ownCfg.DBName = dbname
	db := open(&ownCfg)
	limited := ownCfg
	limited.User, limited.Passwd = username, password
	app := open(&limited)
	mgr := newFromDB(app, nil)
	must(initSchema(ctx, db))
	must(newFromDB(db, nil).initLegacyReservations(ctx))
	require1419 := func(err error) {
		t.Helper()
		var me *mysql.MySQLError
		if !errors.As(err, &me) || me.Number != 1419 {
			t.Fatalf("expected real MySQL 1419, got %v", err)
		}
	}
	// Direct server control and the real startup path on a fresh database.
	_, e = app.ExecContext(ctx, "CREATE TRIGGER qa38_probe BEFORE INSERT ON qa_points FOR EACH ROW SET @qa_probe=2")
	require1419(e)
	e = qaaccount.Initialize(ctx, app)
	require1419(e)
	if !strings.Contains(e.Error(), "qa38_0_i") || !strings.Contains(e.Error(), "DBA") {
		t.Fatal("missing operator diagnostic", e)
	}
	// DBA bootstraps; the application sees and verifies these definitions but
	// still has no global privilege to issue CREATE TRIGGER.
	must(qaaccount.Initialize(ctx, db))
	var body string
	must(db.QueryRowContext(ctx, `SELECT ACTION_STATEMENT FROM information_schema.triggers WHERE trigger_schema=DATABASE() AND trigger_name='qa38_2_i'`).Scan(&body))
	replace := func(timing, event, table, action string) {
		t.Helper()
		exec(db, "DROP TRIGGER qa38_2_i")
		exec(db, fmt.Sprintf("CREATE TRIGGER qa38_2_i %s %s ON %s FOR EACH ROW %s", timing, event, table, action))
	}
	formatted := strings.ReplaceAll(body, "BEGIN IF", "begin\n  if")
	formatted = strings.ReplaceAll(formatted, "qa_tenant_points", "`qa_tenant_points`")
	replace("AFTER", "INSERT", "qa_points", formatted)
	must(mgr.InitDatabase(ctx))
	must(mgr.InitReservations(ctx))
	n, added, e := mgr.Checkin(ctx, 42, "2099-04-20")
	must(e)
	if !added {
		t.Fatal("synthetic check-in denied")
	}
	var mirrored int64
	must(db.QueryRowContext(ctx, `SELECT units FROM qa_tenant_points WHERE tenant_id=? AND community_id=? AND user_id=42`, tenant.DefaultTenantID, tenant.DefaultCommunityID).Scan(&mirrored))
	if mirrored != n {
		t.Fatal("preinstalled trigger failed to mirror")
	}
	for _, bad := range []struct{ timing, event, table, action string }{
		{"BEFORE", "INSERT", "qa_points", body},
		{"AFTER", "UPDATE", "qa_points", body},
		{"AFTER", "INSERT", "qa_tenant_points", body},
		{"AFTER", "INSERT", "qa_points", strings.Replace(body, tenant.DefaultTenantID, tenant.DefaultCommunityID, 1)},
	} {
		replace(bad.timing, bad.event, bad.table, bad.action)
		e = qaaccount.Initialize(ctx, app)
		if e == nil || !strings.Contains(e.Error(), "qa38_2_i") || !strings.Contains(e.Error(), "与版本定义不符") {
			t.Fatal("expected trigger definition rejection", e)
		}
	}
	replace("AFTER", "INSERT", "qa_points", body)
	must(qaaccount.Initialize(ctx, app))
	exec(db, "DROP TRIGGER qa38_2_i")
	e = qaaccount.Initialize(ctx, app)
	require1419(e)
	if !strings.Contains(e.Error(), "qa38_2_i") {
		t.Fatal(e)
	}
	must(qaaccount.Initialize(ctx, db))
	must(qaaccount.Initialize(ctx, app))
	exec(root, "REVOKE TRIGGER ON "+dbname+".* FROM "+ident)
	// MySQL refreshes schema-level grants when selecting the database on a
	// new session. A pooled session can still hold its original grants.
	e = qaaccount.Initialize(ctx, open(&limited))
	if e == nil || !strings.Contains(e.Error(), "元数据") || !strings.Contains(e.Error(), "qa38_0_i") {
		t.Fatal("missing table-scoped metadata privilege", e)
	}
	exec(root, "GRANT TRIGGER ON "+dbname+".* TO "+ident)
	must(qaaccount.Initialize(ctx, open(&limited)))

}
