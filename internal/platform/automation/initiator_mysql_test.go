// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package automation

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/integrations"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLWorkflowInitiatorReauthorization(t *testing.T) {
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
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(err)
	runner.LockName = name
	_, err = runner.Apply(ctx, raw)
	must(err)
	db := database.NewPlatformDB(raw)
	admin, err := identity.NewService(db, database.DialectMySQL).SetupLocalAdmin(ctx, "workflow_author", "Workflow author", "WorkflowFixture123!")
	must(err)
	owner := tenant.DefaultSelfHostedContext(admin.UserID, "en-US")
	ownerCtx := tenant.WithContext(ctx, owner)
	asset, err := tenantstore.NewRepository(db).BindManagedChat(ownerCtx, owner.CommunityID, -1002345678917, tenant.ChatTypeChannel, "Workflow fixture", "")
	must(err)
	initiator := owner
	initiator.ActorID = database.NewUUIDv7Hex()
	initiatorCtx := tenant.WithContext(ctx, initiator)
	exec(`INSERT INTO platform_users(id,username,display_name,status) VALUES(?, 'workflow_initiator', 'Initiator', 'active')`, initiator.ActorID)
	exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'community_member','active')`, owner.TenantID, initiator.ActorID)
	grant := func(role string) {
		t.Helper()
		exec(`INSERT INTO team_community_grants(tenant_id,user_id,community_id,role) VALUES(?,?,?,?)
			ON DUPLICATE KEY UPDATE role=VALUES(role)`, owner.TenantID, initiator.ActorID, owner.CommunityID, role)
	}
	st := New(db, database.DialectMySQL, nil)
	now := time.Now()
	st.now = func() time.Time { return now }
	save := func(kind string, steps ...Step) Rule {
		t.Helper()
		rule, err := st.Save(ownerCtx, owner.CommunityID, "", 0, true, Definition{Name: kind, Trigger: kind, Then: steps})
		must(err)
		return rule
	}
	process := func(want bool) {
		t.Helper()
		worked, err := st.ProcessOne(ctx)
		if err != nil || worked != want {
			t.Fatalf("processed=%v, want %v: %v", worked, want, err)
		}
	}
	assertRun := func(run, state string, step, actions int) {
		t.Helper()
		var current string
		var currentStep, count int
		must(raw.QueryRowContext(ctx, `SELECT r.state,r.step,
			(SELECT COUNT(*) FROM workflow_actions a WHERE a.tenant_id=r.tenant_id AND a.run_id=r.id)
			FROM workflow_runs r WHERE r.tenant_id=? AND r.id=?`, owner.TenantID, run).Scan(&current, &currentStep, &count))
		if current != state || currentStep != step || count != actions {
			t.Fatalf("run %s is %s at step %d with %d actions, want %s/%d/%d", run, current, currentStep, count, state, step, actions)
		}
	}

	manual := save(Manual, Step{Kind: "notice", Text: "manual notice"})
	grant("operator")
	queued, err := st.Start(initiatorCtx, owner.CommunityID, manual.ID, asset.ID, "queued.manual")
	must(err)
	assertRun(queued, "queued", 0, 0)
	exec(`DELETE FROM team_community_grants WHERE tenant_id=? AND user_id=? AND community_id=?`, owner.TenantID, initiator.ActorID, owner.CommunityID)
	process(true)
	assertRun(queued, "cancelled", 0, 0)

	external := save(External, Step{Kind: "wait", Seconds: 4}, Step{Kind: "notice", Text: "external notice"})
	grant("community_admin")
	keys := integrations.New(db, database.DialectMySQL, nil)
	key := func(scope tenant.Context, expires int64) integrations.KeyPrincipal {
		t.Helper()
		_, secret, err := keys.CreateKey(tenant.WithContext(ctx, scope), owner.CommunityID, "Workflow fixture", []string{"workflows.run"}, expires)
		must(err)
		auth, err := keys.Authenticate(ctx, secret, owner.CommunityID, "workflows.run")
		must(err)
		return auth
	}
	startExternal := func(rule Rule, request string, auth integrations.KeyPrincipal) (string, error) {
		return st.StartExternal(initiatorCtx, owner.CommunityID, rule.ID, asset.ID, strings.Repeat(request, 40), auth.ID, auth.Generation)
	}
	credential := key(initiator, 0)
	if _, err := startExternal(external, "f", key(owner, 0)); !errors.Is(err, ErrDenied) {
		t.Fatalf("an API key tied to another actor was accepted: %v", err)
	}
	running, err := startExternal(external, "a", credential)
	must(err)
	process(true)
	assertRun(running, "running", 1, 1)
	grant("operator")
	now = now.Add(5 * time.Second)
	process(true)
	assertRun(running, "cancelled", 1, 1)
	if _, err := startExternal(external, "b", credential); !errors.Is(err, ErrDenied) {
		t.Fatalf("former community manager could start another external run: %v", err)
	}

	// The same user can still run an authorized manual workflow as an operator.
	allowed, err := st.Start(initiatorCtx, owner.CommunityID, manual.ID, asset.ID, "new-manual")
	must(err)
	process(true)
	assertRun(allowed, "done", 1, 1)

	bound := save(Bound, Step{Kind: "notice", Text: "bound notice"})
	must(db.Scoped().WithTenantTx(ownerCtx, nil, func(tx *database.TenantTx) error {
		return st.ChatBound(ownerCtx, tx, asset)
	}))
	process(true)
	var boundRun string
	must(raw.QueryRowContext(ctx, `SELECT id FROM workflow_runs WHERE tenant_id=? AND workflow_id=?`, owner.TenantID, bound.ID).Scan(&boundRun))
	assertRun(boundRun, "done", 1, 1)
	process(false)

	grant("community_admin")
	approval := save(External, Step{Kind: "approval", Text: "review external run"}, Step{Kind: "notice", Text: "approval notice"})
	parked, err := startExternal(approval, "c", credential)
	must(err)
	process(true)
	assertRun(parked, "approval", 0, 0)
	var approvedAt int64
	must(raw.QueryRowContext(ctx, `SELECT updated_at FROM workflow_runs WHERE tenant_id=? AND id=?`, owner.TenantID, parked).Scan(&approvedAt))
	now = now.Add(externalApprovalRecheck)
	process(true)
	assertRun(parked, "approval", 0, 0)
	var recheckedAt int64
	must(raw.QueryRowContext(ctx, `SELECT updated_at FROM workflow_runs WHERE tenant_id=? AND id=?`, owner.TenantID, parked).Scan(&recheckedAt))
	if recheckedAt != approvedAt {
		t.Fatal("a credential recheck changed the parked approval record")
	}
	changedToken, err := keys.Rotate(initiatorCtx, owner.CommunityID, credential.ID, false)
	must(err)
	if _, err := startExternal(external, "d", credential); !errors.Is(err, ErrDenied) {
		t.Fatalf("pre-rotation authorization enqueued a run: %v", err)
	}
	fresh, err := keys.Authenticate(ctx, changedToken, owner.CommunityID, "workflows.run")
	must(err)
	ready, err := startExternal(external, "e", fresh)
	must(err)
	process(false)
	now = now.Add(externalApprovalRecheck)
	process(true)
	assertRun(parked, "cancelled", 0, 0)
	process(true)
	assertRun(ready, "running", 1, 1)
	now = now.Add(5 * time.Second)
	process(true)
	assertRun(ready, "done", 2, 2)

	expiring := key(initiator, now.Add(5*time.Second).Unix())
	expiresOnHold, err := startExternal(approval, "1", expiring)
	must(err)
	process(true)
	assertRun(expiresOnHold, "approval", 0, 0)
	now = now.Add(externalApprovalRecheck)
	process(true)
	assertRun(expiresOnHold, "cancelled", 0, 0)

	legacy, err := startExternal(external, "2", fresh)
	must(err)
	exec(`UPDATE event_outbox SET api_key_id=NULL,api_key_fingerprint=NULL WHERE tenant_id=? AND public_id=?`, owner.TenantID, legacy)
	replay, err := startExternal(external, "2", fresh)
	if err != nil || replay != legacy {
		t.Fatalf("a legacy keyless run lost its idempotency record: %q, %v", replay, err)
	}
	process(true)
	assertRun(legacy, "cancelled", 0, 0)

	removed, err := startExternal(external, "3", fresh)
	must(err)
	must(keys.Remove(initiatorCtx, owner.CommunityID, fresh.ID, false))
	process(true)
	assertRun(removed, "cancelled", 0, 0)
	process(false)
}
