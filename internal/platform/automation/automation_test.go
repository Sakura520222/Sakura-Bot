// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package automation

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-sql-driver/mysql"
)

func TestDefinitionLimitsAndDryRun(t *testing.T) {
	d := Definition{Name: "Review", Trigger: Archived, Contains: "subject", Then: []Step{{Kind: "notice", Text: "Needs review"}}, Otherwise: []Step{{Kind: "wait", Seconds: 10}}}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if branch, actions := d.DryRun("SUBJECT"); branch != "then" || len(actions) != 1 {
		t.Fatal(branch, actions)
	}
	if branch, _ := d.DryRun("unrelated"); branch != "otherwise" {
		t.Fatal(branch)
	}
	d.Then = []Step{{Kind: "tag", Text: "important"}}
	if !errors.Is(d.Validate(), ErrInvalid) {
		t.Fatal("write action needs authorization")
	}
	d.AllowTags = true
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	d.Then = []Step{{Kind: "unknown"}}
	if !errors.Is(d.Validate(), ErrInvalid) {
		t.Fatal("unknown operation")
	}
}

func openWorkflowMySQL(t *testing.T) (*sql.DB, string) {
	t.Helper()
	raw := os.Getenv("MYSQL_TEST_DSN")
	if raw == "" {
		t.Skip("MYSQL_TEST_DSN is not configured")
	}
	cfg, err := mysql.ParseDSN(raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := "sakura_flow_test_" + database.NewUUIDv7Hex()
	if _, err := admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
			t.Error(err)
		}
	})
	cfg.DBName = name
	rawDB, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	return rawDB, name
}

func TestMySQLWorkflowDispatch(t *testing.T) {
	rawDB, name := openWorkflowMySQL(t)
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = name
	if _, err := runner.Apply(t.Context(), rawDB); err != nil {
		t.Fatal(err)
	}
	db := database.NewPlatformDB(rawDB)
	user, err := identity.NewService(db, database.DialectMySQL).SetupLocalAdmin(t.Context(), "workflowowner", "owner", "ExamplePassword123")
	if err != nil {
		t.Fatal(err)
	}
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID, ActorID: user.UserID})
	cid := tenant.DefaultCommunityID
	asset, err := tenantstore.NewRepository(db).BindManagedChat(ctx, cid, -1009876543210, tenant.ChatTypeChannel, "News", "")
	if err != nil {
		t.Fatal(err)
	}
	st := New(db, database.DialectMySQL, billing.NewService(db, database.DialectMySQL).AdmitWorkflow)
	now := time.Now()
	st.now = func() time.Time { return now }
	d := Definition{Name: "Triage", Trigger: Manual, Contains: "news", AllowTags: true, Then: []Step{{Kind: "notice", Text: "old notice"}, {Kind: "approval", Text: "Review tag"}, {Kind: "tag", Text: "reviewed"}, {Kind: "wait", Seconds: 4}}}
	rule, err := st.Save(ctx, cid, "", 0, true, d)
	if err != nil {
		t.Fatal(err)
	}
	first, err := st.Start(ctx, cid, rule.ID, asset.ID, "first")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := st.Start(ctx, cid, rule.ID, asset.ID, "first")
	if err != nil || first != replay {
		t.Fatal(first, replay, err)
	}
	d.Then = []Step{{Kind: "notice", Text: "new notice"}}
	if _, err = st.Save(ctx, cid, rule.ID, rule.Version, true, d); err != nil {
		t.Fatal(err)
	}
	second, err := st.Start(ctx, cid, rule.ID, asset.ID, "second")
	if err != nil {
		t.Fatal(err)
	}
	other := tenant.WithContext(t.Context(), tenant.Context{TenantID: "000000000000700080000000000000ff", ActorID: user.UserID})
	if _, err := st.ReadForMember(other, cid); !errors.Is(err, ErrDenied) {
		t.Fatal("cross tenant read", err)
	}
	step := func(want bool) {
		t.Helper()
		worked, err := st.ProcessOne(t.Context())
		if err != nil || worked != want {
			t.Fatal("worker", worked, err)
		}
	}
	step(true)
	step(true)
	step(false)
	approvalStep := 1
	if err := st.Decide(other, cid, first, "approve", &approvalStep); !errors.Is(err, ErrMissing) {
		t.Fatal("cross tenant approval", err)
	}
	if err := st.Decide(ctx, cid, first, "approve", &approvalStep); err != nil {
		t.Fatal(err)
	}
	step(true)
	step(true)
	step(true)
	step(false)
	now = now.Add(5 * time.Second)
	step(true)
	step(true)
	step(false)
	overview, err := st.ReadForMember(ctx, cid)
	if err != nil || len(overview.Runs) != 2 || len(overview.Activity) != 5 {
		t.Fatalf("overview %+v: %v", overview, err)
	}
	for _, run := range overview.Runs {
		if run.State != "done" || run.ID == first && run.Version != 1 || run.ID == second && run.Version != 2 {
			t.Fatalf("snapshot: %+v", run)
		}
	}
	var n int
	if err := rawDB.QueryRow("SELECT COUNT(*) FROM workflow_asset_tags WHERE tenant_id=? AND asset_id=? AND label='reviewed'", asset.TenantID, asset.ID).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	d.Trigger = Bound
	d.Contains = ""
	bind, err := st.Save(ctx, cid, "", 0, true, d)
	if err != nil {
		t.Fatal(err)
	}
	abort := errors.New("rollback")
	err = db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := st.ChatBound(ctx, tx, asset); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	step(false)
	if _, err := st.Save(ctx, cid, "", 0, true, d); !errors.Is(err, billing.ErrEntitlementExceeded) {
		t.Fatal("free workflow quota", err)
	}
	if err := db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error { return st.ChatBound(ctx, tx, asset) }); err != nil {
		t.Fatal(err)
	}
	step(true)
	if err := rawDB.QueryRow("SELECT COUNT(*) FROM workflow_runs WHERE tenant_id=? AND workflow_id=? AND state='done'", asset.TenantID, bind.ID).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err := st.Remove(ctx, cid, bind.ID, bind.Version); err != nil {
		t.Fatal(err)
	}
	d.Trigger = "schedule"
	d.Asset = asset.ID
	d.Cron = "* * * * *"
	scheduled, err := st.Save(ctx, cid, "", 0, true, d)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(65 * time.Second)
	if worked, err := st.TickSchedule(t.Context()); !worked || err != nil {
		t.Fatal(worked, err)
	}
	if worked, err := st.TickSchedule(t.Context()); worked || err != nil {
		t.Fatal("replayed cron", worked, err)
	}
	step(true)
	if err := st.Remove(ctx, cid, scheduled.ID, scheduled.Version); err != nil {
		t.Fatal(err)
	}
	d.Trigger = Archived
	d.Cron = ""
	d.Asset = ""
	d.Contains = "urgent"
	d.Then = []Step{{Kind: "notice", Text: "archived notice"}}
	if _, err := st.Save(ctx, cid, "", 0, true, d); err != nil {
		t.Fatal(err)
	}
	archive := knowledgearchive.NewStore(db.Scoped(), database.DialectMySQL).WithChangeHook(st.ArchiveChanged)
	if _, err := archive.SetEnabled(ctx, *asset, true); err != nil {
		t.Fatal(err)
	}
	msg := knowledgearchive.Mutation{MessageID: 22, PublishedAt: time.Now().Unix() + 1, Text: "Urgent issue"}
	if err := archive.Apply(ctx, *asset, 10, []knowledgearchive.Mutation{msg}); err != nil {
		t.Fatal(err)
	}
	step(true)
	msg.MessageID++
	if err := archive.Apply(ctx, *asset, 11, []knowledgearchive.Mutation{msg}); err != nil {
		t.Fatal(err)
	}
	if err := archive.Apply(ctx, *asset, 12, []knowledgearchive.Mutation{{MessageID: msg.MessageID, Deleted: true}}); err != nil {
		t.Fatal(err)
	}
	step(true)
	step(false)
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM workflow_actions WHERE tenant_id=? AND detail='archived notice'`, asset.TenantID).Scan(&n); err != nil || n != 1 {
		t.Fatal("withdrawn source", n, err)
	}
	d.Trigger = Manual
	d.Contains = ""
	d.Then = []Step{{Kind: "notice", Text: "simulated failure"}}
	if _, err := st.Save(ctx, cid, rule.ID, 2, true, d); err != nil {
		t.Fatal(err)
	}
	fault, err := st.Start(ctx, cid, rule.ID, asset.ID, "failure")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TRIGGER block_notice BEFORE INSERT ON workflow_actions FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='test failure'`); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		worked, err := st.ProcessOne(t.Context())
		if !worked || err == nil {
			t.Fatal("unrecorded failure", worked, err)
		}
		now = now.Add(time.Minute)
	}
	step(false)
	if _, err := rawDB.Exec(`DROP TRIGGER block_notice`); err != nil {
		t.Fatal(err)
	}
	failedStep := 0
	if err := st.Decide(ctx, cid, fault, "retry", &failedStep); err != nil {
		t.Fatal(err)
	}
	step(true)
	cancelled, err := st.Start(ctx, cid, rule.ID, asset.ID, "revoked")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec("UPDATE tenant_members SET status='revoked' WHERE tenant_id=? AND user_id=?", asset.TenantID, user.UserID); err != nil {
		t.Fatal(err)
	}
	step(true)
	var state string
	if err := rawDB.QueryRow("SELECT state FROM workflow_runs WHERE tenant_id=? AND id=?", asset.TenantID, cancelled).Scan(&state); err != nil || state != "cancelled" {
		t.Fatal(state, err)
	}
}
