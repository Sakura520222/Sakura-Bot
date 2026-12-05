// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package automation

import (
	"context"
	"errors"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLWorkflowBlockingHeadsForMember(t *testing.T) {
	raw, name := openWorkflowMySQL(t)
	ctx := t.Context()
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
	bootstrap, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(err)
	bootstrap.LockName = name
	_, err = bootstrap.Apply(ctx, raw)
	must(err)
	db := database.NewPlatformDB(raw)
	principal, err := identity.NewService(db, database.DialectMySQL).SetupLocalAdmin(ctx, "recovery_owner", "Recovery owner", "FixtureAdmin123!")
	must(err)
	tc := tenant.DefaultSelfHostedContext(principal.UserID, "en-US")
	owner := tenant.WithContext(ctx, tc)
	repo := tenantstore.NewRepository(db)
	store := New(db, database.DialectMySQL, nil)
	save := func(scope context.Context, cid, name string) Rule {
		t.Helper()
		rule, err := store.Save(scope, cid, "", 0, true, Definition{Name: name, Trigger: Manual,
			Then: []Step{{Kind: "notice", Text: "Unpublished workflow action"}}})
		must(err)
		return rule
	}
	start := func(scope context.Context, cid string, rule Rule, asset, key string) string {
		t.Helper()
		id, err := store.Start(scope, cid, rule.ID, asset, key)
		must(err)
		return id
	}
	chatID := int64(-1002345678950)
	type blocked struct {
		run, asset, state, reason string
	}
	makeBlocked := func(scope context.Context, cid string, rule Rule, state, reason string) blocked {
		t.Helper()
		chatID--
		asset, err := repo.BindManagedChat(scope, cid, chatID, tenant.ChatTypeChannel, "Recovery asset", "")
		must(err)
		id := start(scope, cid, rule, asset.ID, "head")
		attempts := 0
		if state == "failed" {
			attempts = 5
			exec(`INSERT INTO event_dead_letters(run_id,tenant_id,reason,created_at) VALUES(?,?,?,1)`, id, asset.TenantID, reason)
		}
		exec(`UPDATE workflow_runs SET state=?,attempts=? WHERE tenant_id=? AND id=?`, state, attempts, asset.TenantID, id)
		exec(`UPDATE event_partition_locks SET due_at=0 WHERE tenant_id=? AND community_id=? AND asset_id=?`, asset.TenantID, cid, asset.ID)
		return blocked{run: id, asset: asset.ID, state: state, reason: reason}
	}

	rule := save(owner, tc.CommunityID, "Recovery rule")
	failed := makeBlocked(owner, tc.CommunityID, rule, "failed", "execution_failed")
	approval := makeBlocked(owner, tc.CommunityID, rule, "approval", "")
	missing := makeBlocked(owner, tc.CommunityID, rule, "failed", "definition_unavailable")
	hiddenReason := makeBlocked(owner, tc.CommunityID, rule, "failed", "Private database error")
	for range blockingHeadPageSize - 3 {
		makeBlocked(owner, tc.CommunityID, rule, "approval", "")
	}
	firstLater := start(owner, tc.CommunityID, rule, failed.asset, "next")
	for range 50 {
		start(owner, tc.CommunityID, rule, failed.asset, database.NewUUIDv7Hex())
	}
	overview, err := store.ReadForMember(owner, tc.CommunityID)
	must(err)
	for _, run := range overview.Runs {
		if run.ID == failed.run {
			t.Fatal("fixture failed to put the blocking head outside recent history")
		}
	}

	otherCommunity := database.NewUUIDv7Hex()
	exec(`INSERT INTO communities(id,tenant_id,slug,name) VALUES(?,?,'recovery-other','Other')`, otherCommunity, tc.TenantID)
	other := makeBlocked(owner, otherCommunity, save(owner, otherCommunity, "Other community rule"), "failed", "execution_failed")
	newActor := func(tid, username, role string) string {
		t.Helper()
		id := database.NewUUIDv7Hex()
		exec(`INSERT INTO platform_users(id,username,display_name,status) VALUES(?,?,?,'active')`, id, username, username)
		exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')`, tid, id, role)
		return id
	}
	foreign, foreignCommunity, err := repo.CreateTenant(ctx, "recovery-foreign", "Foreign tenant", "en-US", "UTC")
	must(err)
	foreignOwner := tenant.WithContext(ctx, tenant.Context{TenantID: foreign.ID, ActorID: newActor(foreign.ID, "recovery_foreign", "tenant_owner")})
	theirs := makeBlocked(foreignOwner, foreignCommunity.ID, save(foreignOwner, foreignCommunity.ID, "Foreign rule"), "approval", "")
	operatorID := newActor(tc.TenantID, "recovery_operator", "community_member")
	exec(`INSERT INTO team_community_grants(tenant_id,user_id,community_id,role) VALUES(?,?,?,'operator')`, tc.TenantID, operatorID, tc.CommunityID)
	operator := tenant.WithContext(ctx, tenant.Context{TenantID: tc.TenantID, ActorID: operatorID})
	for _, scope := range []struct {
		ctx context.Context
		cid string
	}{{operator, otherCommunity}, {owner, foreignCommunity.ID}, {foreignOwner, tc.CommunityID}} {
		if _, err := store.BlockingHeadsForMember(scope.ctx, scope.cid, ""); !errors.Is(err, ErrDenied) {
			t.Fatalf("cross-scope workflow recovery: %v", err)
		}
	}
	for _, scope := range []struct {
		ctx       context.Context
		cid, want string
	}{{owner, otherCommunity, other.run}, {foreignOwner, foreignCommunity.ID, theirs.run}} {
		page, err := store.BlockingHeadsForMember(scope.ctx, scope.cid, "")
		must(err)
		if len(page.Items) != 1 || page.Items[0].ID != scope.want || !page.CanDecide || page.Next != "" {
			t.Fatalf("scope received unexpected recovery data: %+v", page)
		}
	}

	page, err := store.BlockingHeadsForMember(operator, tc.CommunityID, "")
	must(err)
	if len(page.Items) != blockingHeadPageSize || page.Next == "" || page.CanDecide {
		t.Fatalf("unexpected operator page: %+v", page)
	}
	last, err := store.BlockingHeadsForMember(owner, tc.CommunityID, page.Next)
	must(err)
	if len(last.Items) != 1 || last.Next != "" || !last.CanDecide {
		t.Fatalf("unexpected continuation: %+v", last)
	}
	if _, err := store.BlockingHeadsForMember(owner, tc.CommunityID, "bad"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid cursor was accepted: %v", err)
	}
	items := append(page.Items, last.Items...)
	byRun := make(map[string]BlockingHead, len(items))
	for i, item := range items {
		if item.WorkflowID != rule.ID || item.Name != "Recovery rule" || item.AssetName != "Recovery asset" ||
			(i > 0 && items[i-1].AssetID >= item.AssetID) {
			t.Fatalf("unexpected, duplicate or unordered head: %+v", item)
		}
		byRun[item.ID] = item
	}
	old := byRun[failed.run]
	if old.State != failed.state || old.Reason != failed.reason || old.Attempts != 5 || old.QueuedAfter != 51 ||
		byRun[approval.run].State != "approval" || byRun[missing.run].Reason != missing.reason || byRun[hiddenReason.run].Reason != "" {
		t.Fatalf("incorrect recovery metadata for the older head: %+v", old)
	}

	step, staleStep := 0, 1
	if err := store.Decide(operator, tc.CommunityID, failed.run, "retry", &step); !errors.Is(err, ErrDenied) {
		t.Fatalf("operator mutated the recovery queue: %v", err)
	}
	if err := store.Decide(owner, tc.CommunityID, failed.run, "retry", &staleStep); !errors.Is(err, ErrConflict) {
		t.Fatalf("retry accepted a stale step: %v", err)
	}
	must(store.Decide(owner, tc.CommunityID, failed.run, "retry", &step))
	worked, err := store.ProcessOne(ctx)
	must(err)
	if !worked {
		t.Fatal("retried head was not dispatched")
	}
	var state, later string
	must(raw.QueryRowContext(ctx, `SELECT state FROM workflow_runs WHERE tenant_id=? AND id=?`, tc.TenantID, failed.run).Scan(&state))
	must(raw.QueryRowContext(ctx, `SELECT state FROM workflow_runs WHERE tenant_id=? AND id=?`, tc.TenantID, firstLater).Scan(&later))
	if state != "done" || later != "queued" {
		t.Fatalf("retry changed dispatch order: head=%s next=%s", state, later)
	}
	must(store.Decide(owner, tc.CommunityID, approval.run, "cancel", nil))
	fresh, err := store.BlockingHeadsForMember(owner, tc.CommunityID, "")
	must(err)
	for _, item := range fresh.Items {
		if item.ID == failed.run || item.ID == approval.run {
			t.Fatalf("resolved head is still listed: %+v", item)
		}
	}
}
