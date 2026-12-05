// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLEdgeIndexHistoryPinsAndCommit(t *testing.T) {
	db := isolatedMySQLWikiStore(t).DB
	ctx := t.Context()
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = "edge-index-" + database.NewUUIDv7Hex()
	if _, err = runner.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	pdb := database.NewPlatformDB(db)
	ident := identity.NewService(pdb, database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	bill := billing.NewService(pdb, database.DialectMySQL)
	archive := knowledgearchive.NewStore(pdb.Scoped(), database.DialectMySQL)
	edge := edgerelay.New(pdb, database.DialectMySQL, bill, archive)
	const code = "EDGE-INDEX-FIXTURE"
	if _, err = ident.CreateInviteCode(ctx, "", code, 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	user, err := ident.RegisterWithInvite(ctx, code, "edgeowner", "edgeowner", "SyntheticStrongPass123", "Fixture", "en-US", "", "")
	if err != nil {
		t.Fatal(err)
	}
	const creator = 1001
	if err = ident.LinkTelegram(ctx, user.SessionID, user.AccessToken, identity.TelegramOIDCProfile{TelegramID: creator, Subject: "fixture-edgeowner"}); err != nil {
		t.Fatal(err)
	}
	actor := tenant.Context{TenantID: user.Principal.TenantID, ActorID: user.Principal.UserID, Roles: user.Principal.Roles}
	owner := tenant.WithContext(ctx, actor)
	if _, err = bill.UpsertSubscription(owner, "pro", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	community, err := repo.DefaultCommunityID(owner)
	if err != nil {
		t.Fatal(err)
	}
	chat, err := repo.BindManagedChat(owner, community, -1001234567890, tenant.ChatTypeChannel, "Fixture", "fixture_channel")
	if err != nil {
		t.Fatal(err)
	}
	paired, err := edge.Pair(owner, "fixture index device", 7, true)
	if err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	device := paired.Device.ID
	if _, err = edge.Claim(ctx, device, edgerelay.Claim{Code: paired.Code, Public: pub, Proof: ed25519.Sign(key, edgerelay.PairProof(device, paired.Code, pub))}); err != nil {
		t.Fatal(err)
	}
	if err = edge.Confirm(owner, device, edgerelay.Hash(pub)); err != nil {
		t.Fatal(err)
	}
	principal := edgerelay.Principal{ID: device, Tenant: actor.TenantID, Owner: actor.ActorID, TelegramID: creator, Generation: 1}
	pin := edgerelay.IndexHistoryPin{MainBotID: 123, Revision: 7, Generation: time.Now().UnixMilli()}
	current := pin
	timestamp := time.Now().Add(-time.Hour).Unix()
	var imports int
	var revokeBeforeCommit bool
	hooks := edgerelay.IndexHistoryHooks{
		Authorize: func(_ context.Context, target tenant.ManagedChat, user int64) (edgerelay.IndexHistoryPin, error) {
			if target.ID != chat.ID || target.CommunityID != community || user != creator {
				t.Fatal("unexpected authorization scope")
			}
			return current, nil
		},
		Verify: func(_ context.Context, target tenant.ManagedChat, user int64, ids []int64) (edgerelay.IndexHistoryPin, []knowledgearchive.Mutation, error) {
			if target.ID != chat.ID || user != creator || len(ids) != 2 || ids[0] != 101 || ids[1] != 100 {
				t.Fatal("unexpected candidate IDs")
			}
			verified := current
			if revokeBeforeCommit {
				current.Revision++
			}
			return verified, []knowledgearchive.Mutation{
				{MessageID: 101, PublishedAt: timestamp, ChangedAt: timestamp, Text: "canonical body", ProtectionKnown: true},
				{MessageID: 100, PublishedAt: timestamp - 8*86400, ChangedAt: timestamp - 8*86400, Text: "out of range", ProtectionKnown: true},
			}, nil
		},
		Gate: func(_ context.Context, tx *database.TenantTx, target tenant.ManagedChat, expected edgerelay.IndexHistoryPin, user int64) error {
			if tx.TenantID() != actor.TenantID || tx.CommunityID() != community || target.ID != chat.ID || user != creator || expected != current {
				return edgerelay.ErrDenied
			}
			return nil
		},
		Import: func(_ context.Context, tx *database.TenantTx, target tenant.ManagedChat, input knowledgearchive.VerifiedIndexHistory) (int, error) {
			imports++
			if tx.TenantID() != actor.TenantID || tx.CommunityID() != community || target.ID != chat.ID || input.DeviceID != device || input.MainBotID != pin.MainBotID ||
				input.EnrollmentRevision != pin.Revision || input.Generation != pin.Generation || len(input.Items) != 1 ||
				input.Items[0].MessageID != 101 || input.Items[0].Text != "canonical body" {
				t.Fatalf("unverified content or scope reached commit: %+v", input)
			}
			return 1, nil
		},
	}
	legacyCheck := func(context.Context, tenant.ManagedChat, int64) error {
		t.Fatal("index job entered the legacy private import path")
		return edgerelay.ErrDenied
	}
	if _, err = edge.StartIndexHistory(owner, device, community, chat.ID, 7, 20, false, pin.Revision, hooks); !errors.Is(err, edgerelay.ErrInput) {
		t.Fatalf("accepted a job without explicit consent: %v", err)
	}
	if _, err = edge.StartIndexHistory(owner, device, community, chat.ID, 7, 20, true, pin.Revision-1, hooks); !errors.Is(err, edgerelay.ErrConflict) {
		t.Fatalf("accepted a stale enrollment: %v", err)
	}
	job, err := edge.StartIndexHistory(owner, device, community, chat.ID, 7, 20, true, pin.Revision, hooks)
	if err != nil {
		t.Fatal(err)
	}
	var oldRunnable int
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM edge_history_jobs WHERE id=? AND state='queued'`, job).Scan(&oldRunnable); err != nil || oldRunnable != 0 {
		t.Fatalf("older worker would claim index job: %d %v", oldRunnable, err)
	}
	instance := database.NewUUIDv7Hex()
	work, err := edge.Pull(ctx, principal, instance, legacyCheck, hooks)
	if err != nil || work == nil || work.ID != job {
		t.Fatalf("could not claim index job: %+v %v", work, err)
	}
	report := edgerelay.Report{Lease: edgerelay.Lease{Job: job, Instance: instance, Fence: work.Fence}, Offset: 100, Seen: 2, Done: true,
		Messages: []edgerelay.Message{{ID: 101, Date: timestamp, Edited: timestamp, Text: "device body"}, {ID: 100, Date: timestamp, Edited: timestamp, Text: "device date"}},
	}
	receipt := edgerelay.Hash([]byte("synthetic successful receipt"))
	if err = edge.Report(ctx, principal, report, receipt, legacyCheck, hooks); err != nil {
		t.Fatal(err)
	}
	if err = edge.Report(ctx, principal, report, receipt, legacyCheck, hooks); err != nil || imports != 1 {
		t.Fatalf("receipt replay duplicated the import: %d %v", imports, err)
	}
	jobs, err := edge.Jobs(owner, device)
	if err != nil || len(jobs) != 1 || jobs[0].State != "completed" || jobs[0].Saved != 1 {
		t.Fatalf("expected completed verified receipt: %+v %v", jobs, err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE edge_relay_devices SET next_ms=0 WHERE id=?`, device); err != nil {
		t.Fatal(err)
	}
	job, err = edge.StartIndexHistory(owner, device, community, chat.ID, 7, 20, true, pin.Revision, hooks)
	if err != nil {
		t.Fatal(err)
	}
	work, err = edge.Pull(ctx, principal, instance, legacyCheck, hooks)
	if err != nil || work == nil || work.ID != job {
		t.Fatalf("could not claim the second job: %+v %v", work, err)
	}
	report.Job, report.Fence = job, work.Fence
	revokeBeforeCommit = true
	if err = edge.Report(ctx, principal, report, edgerelay.Hash([]byte("stale receipt")), legacyCheck, hooks); !errors.Is(err, edgerelay.ErrDenied) || imports != 1 {
		t.Fatalf("changed enrollment entered commit: %d %v", imports, err)
	}
	var state string
	var offset int
	if err = db.QueryRowContext(ctx, `SELECT state,offset_id FROM edge_history_jobs WHERE id=?`, job).Scan(&state, &offset); err != nil || state != "failed" || offset != 0 {
		t.Fatalf("denied page advanced its cursor: %s %d %v", state, offset, err)
	}
}
