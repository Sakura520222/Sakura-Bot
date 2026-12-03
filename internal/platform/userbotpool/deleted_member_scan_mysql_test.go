// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

type mockDeletedMemberScanner struct {
	mockTransport
	scan func(context.Context, Access, tenant.ManagedChat, int) (CleanupScanPage, []byte, error)
}

func (m mockDeletedMemberScanner) ScanDeletedMembers(ctx context.Context, access Access, chat tenant.ManagedChat, offset int) (CleanupScanPage, []byte, error) {
	return m.scan(ctx, access, chat, offset)
}

type mockDeletedMemberRemover struct {
	mockTransport
	remove func(context.Context, Access, tenant.ManagedChat, int64, int64) (RemovalOutcome, []byte, error)
}

func (m mockDeletedMemberRemover) RemoveDeletedMember(ctx context.Context, access Access, chat tenant.ManagedChat, user, hash int64) (RemovalOutcome, []byte, error) {
	return m.remove(ctx, access, chat, user, hash)
}

func TestMySQLHostedDeletedMemberScanIsolation(t *testing.T) {
	db, fixture := openUserBotMySQLFixture(t)
	ctx, stop := context.WithTimeout(t.Context(), 25*time.Second)
	defer stop()
	migrations, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	migrations.LockName = fixture.DBName
	if _, err = migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	pdb := database.NewPlatformDB(db)
	repo := tenantstore.NewRepository(pdb)
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if err := os.WriteFile(env, []byte("SAKURA_DEPLOY_MODE=saas\nSAKURA_HOSTED_USERBOTS=true\nSAKURA_MASTER_KEK=v1:synthetic-scan-test-key-material\nTELEGRAM_BOT_TOKEN=81:test\nTELEGRAM_WEBHOOK_SECRET=test-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(env, filepath.Join(dir, "config.json"))
	s, err := Open(cfg, pdb, database.DialectMySQL)
	if err != nil || s == nil {
		t.Fatalf("open scan store: %v", err)
	}
	standby, err := Open(cfg, pdb, database.DialectMySQL)
	if err != nil || standby == nil {
		t.Fatalf("open second scan worker: %v", err)
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const session = "synthetic-scanner-session"
	login := mockTransport{login: func(ctx context.Context, expected int64, dialog Dialog) error {
		if err := dialog.Guard(ctx); err != nil {
			return err
		}
		return dialog.Accept(ctx, []byte(session))
	}}
	seed := func(slug string, telegramID, chatID int64) (context.Context, tenant.ManagedChat, string) {
		t.Helper()
		workspace, community, err := repo.CreateTenant(ctx, slug, slug, "en-US", "UTC")
		check(err)
		actor := database.NewUUIDv7Hex()
		_, err = db.ExecContext(ctx, "INSERT INTO platform_users(id,username,display_name) VALUES(?,?,?)", actor, slug, slug)
		check(err)
		_, err = db.ExecContext(ctx, "INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')", workspace.ID, actor)
		check(err)
		_, err = db.ExecContext(ctx, "INSERT INTO user_identities(id,user_id,provider,subject) VALUES(?,?,'telegram_oidc',?)", database.NewUUIDv7Hex(), actor, fmt.Sprint(telegramID))
		check(err)
		scoped := tenant.WithContext(ctx, tenant.Context{TenantID: workspace.ID, CommunityID: community.ID, ActorID: actor, Roles: []string{tenant.RoleTenantOwner}})
		_, err = s.bill.UpsertSubscription(scoped, "pro", time.Now(), nil)
		check(err)
		chat, err := repo.BindManagedChat(scoped, community.ID, chatID, tenant.ChatTypeSupergroup, slug, "")
		check(err)
		account, err := s.Enroll(scoped, true)
		check(err)
		worked, err := s.Step(ctx, login)
		if err != nil || !worked {
			t.Fatalf("authorize fixture account: worked=%v err=%v", worked, err)
		}
		return scoped, *chat, account
	}
	a, chatA, accountA := seed("cleanup-a", 51001, -1008510000001)
	b, chatB, accountB := seed("cleanup-b", 51002, -1008510000002)
	jobA, err := s.StartDeletedMemberScan(a, chatA, accountA, "cleanup-a-request-key")
	check(err)
	replay, err := s.StartDeletedMemberScan(a, chatA, accountA, "cleanup-a-request-key")
	if err != nil || replay.ID != jobA.ID {
		t.Fatalf("same-key scan was not reused: %v", err)
	}
	startedA, resumeA := make(chan struct{}), make(chan struct{})
	mock := mockDeletedMemberScanner{
		mockTransport: login,
		scan: func(ctx context.Context, access Access, chat tenant.ManagedChat, offset int) (CleanupScanPage, []byte, error) {
			scope, err := tenant.RequireContext(ctx)
			if err != nil || scope.TenantID != chat.TenantID || scope.CommunityID != chat.CommunityID ||
				scope.ActorID == "" || string(access.Session) != session || offset != 0 {
				return CleanupScanPage{}, nil, errors.New("unverified scope, session or cursor")
			}
			switch chat.ID {
			case chatA.ID:
				if access.Expected != 51001 {
					return CleanupScanPage{}, nil, ErrMismatch
				}
				close(startedA)
				select {
				case <-ctx.Done():
					return CleanupScanPage{}, nil, ctx.Err()
				case <-resumeA:
				}
			case chatB.ID:
				if access.Expected != 51002 {
					return CleanupScanPage{}, nil, ErrMismatch
				}
			default:
				return CleanupScanPage{}, nil, ErrProtected
			}
			if err := access.Guard(ctx); err != nil {
				return CleanupScanPage{}, nil, err
			}
			return CleanupScanPage{
				Seen: 2, NextOffset: 2, Done: true, DeletedIDs: []int64{87654321},
				DeletedAccessHashes: map[int64]int64{87654321: -196347421},
			}, []byte(session), nil
		},
	}
	resultA := make(chan error, 1)
	go func() {
		worked, err := s.Step(ctx, mock)
		if err == nil && !worked {
			err = errors.New("first worker did not claim its scan")
		}
		resultA <- err
	}()
	select {
	case <-startedA:
	case err := <-resultA:
		t.Fatalf("first scan did not reach the fixture: %v", err)
	case <-ctx.Done():
		t.Fatal("first scan timed out")
	}
	jobB, err := standby.StartDeletedMemberScan(b, chatB, accountB, "cleanup-b-request-key")
	check(err)
	worked, err := standby.Step(ctx, mock)
	if err != nil || !worked {
		t.Fatalf("second tenant could not scan while the first was paused: %v %v", worked, err)
	}
	resultB, err := standby.GetDeletedMemberScan(b, chatB, jobB.ID)
	check(err)
	if resultB.Seen != 2 || resultB.Found != 1 {
		t.Fatalf("second tenant did not commit its scan: %+v", resultB)
	}
	payload, err := json.Marshal(resultB)
	check(err)
	if bytes.Contains(payload, []byte("87654321")) {
		t.Fatal("scan status exposed a roster identifier")
	}
	if _, err := standby.GetDeletedMemberScan(b, chatB, jobA.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign scan was visible: %v", err)
	}
	check(s.CancelDeletedMemberScan(a, chatA, jobA.ID))
	close(resumeA)
	select {
	case err := <-resultA:
		check(err)
	case <-ctx.Done():
		t.Fatal("cancelled scan did not exit")
	}
	result, err := s.GetDeletedMemberScan(a, chatA, jobA.ID)
	check(err)
	if result.State != "cancelled" || result.Seen != 0 || result.Found != 0 {
		t.Fatalf("cancelled scan committed stale progress: %+v", result)
	}

	t.Run("confirmed removal fences", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		// Resume with a new completed scan for A after the cancellation above.
		jobA, err := s.StartDeletedMemberScan(a, chatA, accountA, "cleanup-a-new-request")
		check(err)
		fresh := mock
		fresh.scan = func(ctx context.Context, access Access, chat tenant.ManagedChat, offset int) (CleanupScanPage, []byte, error) {
			if err := access.Guard(ctx); err != nil {
				return CleanupScanPage{}, nil, err
			}
			return CleanupScanPage{Seen: 1, NextOffset: 1, Done: true, DeletedIDs: []int64{87654321},
				DeletedAccessHashes: map[int64]int64{87654321: -196347421}}, []byte(session), nil
		}
		if worked, err := s.Step(ctx, fresh); err != nil || !worked {
			t.Fatalf("fresh scan: worked=%v err=%v", worked, err)
		}
		if _, err := standby.PrepareDeletedMemberRemoval(b, chatB, jobA.ID); err == nil {
			t.Fatal("another tenant prepared a removal for a foreign scan")
		}
		previewA, err := s.PrepareDeletedMemberRemoval(a, chatA, jobA.ID)
		check(err)
		if previewA.Count != 1 || previewA.Ticket == "" {
			t.Fatal("prepare did not return the exact candidate count and a ticket")
		}
		var calls atomic.Int32
		removalAStarted, finishRemovalA := make(chan struct{}), make(chan struct{})
		remover := mockDeletedMemberRemover{mockTransport: login, remove: func(ctx context.Context, access Access, chat tenant.ManagedChat, id, hash int64) (RemovalOutcome, []byte, error) {
			calls.Add(1)
			if err := access.Guard(ctx); err != nil {
				return RemovalReview, nil, err
			}
			if id != 87654321 || hash != -196347421 || string(access.Session) != session {
				return RemovalReview, nil, errors.New("removal did not use the pinned peer and session")
			}
			if chat.ID == chatB.ID && access.Expected == 51002 {
				return RemovalRemoved, []byte(session), nil
			}
			if chat.ID != chatA.ID || access.Expected != 51001 {
				return RemovalReview, nil, errors.New("removal used the wrong tenant or identity")
			}
			close(removalAStarted)
			select {
			case <-ctx.Done():
				return RemovalReview, nil, ctx.Err()
			case <-finishRemovalA:
			}
			return RemovalReview, nil, errors.New("synthetic lost Telegram receipt")
		}}
		if worked, err := s.Step(ctx, remover); err != nil || worked || calls.Load() != 0 {
			t.Fatalf("unconfirmed preview was dispatched: worked=%v calls=%d err=%v", worked, calls.Load(), err)
		}
		if _, err := standby.ConfirmDeletedMemberRemoval(b, chatB, jobB.ID, previewA.Ticket); err == nil {
			t.Fatal("another tenant reused a foreign confirmation ticket")
		}
		_, err = s.ConfirmDeletedMemberRemoval(a, chatA, jobA.ID, previewA.Ticket)
		check(err)
		_, err = s.ConfirmDeletedMemberRemoval(a, chatA, jobA.ID, previewA.Ticket)
		check(err)
		outcomeA := make(chan error, 1)
		go func() {
			worked, err := s.Step(ctx, remover)
			if !worked && err == nil {
				err = errors.New("confirmed removal was not claimed")
			}
			outcomeA <- err
		}()
		select {
		case <-removalAStarted:
		case err := <-outcomeA:
			t.Fatalf("first removal did not reach Telegram: %v", err)
		case <-ctx.Done():
			t.Fatal("first removal timed out")
		}
		previewB, err := standby.PrepareDeletedMemberRemoval(b, chatB, jobB.ID)
		check(err)
		_, err = standby.ConfirmDeletedMemberRemoval(b, chatB, jobB.ID, previewB.Ticket)
		check(err)
		if worked, err := standby.Step(ctx, remover); err != nil || !worked || calls.Load() != 2 {
			t.Fatalf("second tenant removal: worked=%v calls=%d err=%v", worked, calls.Load(), err)
		}
		resultB, err := standby.GetDeletedMemberRemoval(b, chatB, jobB.ID)
		check(err)
		if resultB.State != "completed" || resultB.Removed != 1 {
			t.Fatalf("second tenant removal did not complete: state=%s", resultB.State)
		}
		close(finishRemovalA)
		select {
		case err := <-outcomeA:
			check(err)
		case <-ctx.Done():
			t.Fatal("first removal did not settle")
		}
		resultA, err := s.GetDeletedMemberRemoval(a, chatA, jobA.ID)
		check(err)
		if resultA.State != "review" || resultA.Review != 1 {
			t.Fatalf("uncertain dispatch is not under review: state=%s", resultA.State)
		}
		if worked, err := standby.Step(ctx, remover); err != nil || worked || calls.Load() != 2 {
			t.Fatalf("terminal removals were replayed: worked=%v calls=%d err=%v", worked, calls.Load(), err)
		}
	})
}
