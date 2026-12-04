// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package automation

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLWorkflowRuntimeProcessesIndependentPartitionsConcurrently(t *testing.T) {
	raw, name := openWorkflowMySQL(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(err)
	runner.LockName = name
	_, err = runner.Apply(t.Context(), raw)
	must(err)
	db := database.NewPlatformDB(raw)
	user, err := identity.NewService(db, database.DialectMySQL).SetupLocalAdmin(t.Context(), "parallelowner", "owner", "ExamplePassword123")
	must(err)
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID, ActorID: user.UserID})
	cid := tenant.DefaultCommunityID
	repo := tenantstore.NewRepository(db)
	firstAsset, err := repo.BindManagedChat(ctx, cid, -1009876543220, tenant.ChatTypeChannel, "Blocked", "")
	must(err)
	otherAsset, err := repo.BindManagedChat(ctx, cid, -1009876543221, tenant.ChatTypeChannel, "Independent", "")
	must(err)
	st := New(db, database.DialectMySQL, nil)
	def := Definition{Name: "Parallel workflow", Trigger: Manual, AllowTags: true, Then: []Step{{Kind: "tag", Text: "busy"}}}
	rule, err := st.Save(ctx, cid, "", 0, true, def)
	must(err)
	first, err := st.Start(ctx, cid, rule.ID, firstAsset.ID, "first")
	must(err)
	def.Then = []Step{{Kind: "notice", Text: "next"}}
	_, err = st.Save(ctx, cid, rule.ID, rule.Version, true, def)
	must(err)
	samePartition, err := st.Start(ctx, cid, rule.ID, firstAsset.ID, "same")
	must(err)
	independent, err := st.Start(ctx, cid, rule.ID, otherAsset.ID, "independent")
	must(err)
	_, err = raw.ExecContext(ctx, `UPDATE event_partition_locks SET due_at=? WHERE tenant_id=? AND community_id=? AND asset_id=?`,
		time.Now().Add(-time.Minute).UnixMilli(), firstAsset.TenantID, cid, firstAsset.ID)
	must(err)
	_, err = raw.ExecContext(ctx, `INSERT INTO workflow_asset_tags(tenant_id,asset_id,label) VALUES(?,?,'busy')`, firstAsset.TenantID, firstAsset.ID)
	must(err)
	block, err := raw.BeginTx(ctx, nil)
	must(err)
	defer block.Rollback()
	var label string
	must(block.QueryRowContext(ctx, `SELECT label FROM workflow_asset_tags WHERE tenant_id=? AND asset_id=? AND label='busy' FOR UPDATE`, firstAsset.TenantID, firstAsset.ID).Scan(&label))

	workerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	var workerLog bytes.Buffer
	go func() {
		defer close(done)
		st.Run(workerCtx, slog.New(slog.NewTextHandler(&workerLog, nil)))
	}()
	defer func() {
		stop()
		select {
		case <-done:
			if t.Failed() && workerLog.Len() != 0 {
				t.Log(workerLog.String())
			}
		case <-time.After(2 * time.Second):
			t.Error("workflow runtime did not stop")
		}
	}()
	status := func(ctx context.Context, id string) (string, int) {
		t.Helper()
		var state string
		var attempts int
		must(raw.QueryRowContext(ctx, `SELECT state,attempts FROM workflow_runs WHERE tenant_id=? AND id=?`, firstAsset.TenantID, id).Scan(&state, &attempts))
		return state, attempts
	}
	waitDone := func(id string) {
		t.Helper()
		deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			state, _ := status(deadline, id)
			if state == "done" {
				return
			}
			select {
			case <-deadline.Done():
				t.Fatalf("run %s did not finish (state %s)", id, state)
			case <-ticker.C:
			}
		}
	}
	probeDeadline, cancelProbe := context.WithTimeout(ctx, 3*time.Second)
	defer cancelProbe()
	for {
		probe, err := raw.BeginTx(probeDeadline, nil)
		must(err)
		var seq int64
		err = probe.QueryRowContext(probeDeadline, `SELECT head_seq FROM event_partition_locks
			WHERE tenant_id=? AND community_id=? AND asset_id=? FOR UPDATE SKIP LOCKED`,
			firstAsset.TenantID, cid, firstAsset.ID).Scan(&seq)
		must(probe.Rollback())
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		must(err)
		time.Sleep(20 * time.Millisecond)
	}
	waitDone(independent)
	for _, id := range []string{first, samePartition} {
		if state, attempts := status(ctx, id); state != "queued" || attempts != 0 {
			t.Fatalf("blocked partition run %s changed to %s after %d attempts", id, state, attempts)
		}
	}
	must(block.Commit())
	waitDone(samePartition)
	if state, _ := status(ctx, first); state != "done" {
		t.Fatalf("same-partition successor overtook first run (%s)", state)
	}
	var n int
	must(raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflow_actions WHERE tenant_id=? AND run_id IN (?,?,?)`, firstAsset.TenantID, first, samePartition, independent).Scan(&n))
	if n != 3 {
		t.Fatalf("expected three actions, got %d", n)
	}
}
