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

func TestMySQLHostedDeletedMemberScanIsolation(t *testing.T) {
	db, fixture := openUserBotMySQLFixture(t)
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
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
			return CleanupScanPage{Seen: 2, NextOffset: 2, Done: true, DeletedIDs: []int64{87654321}}, []byte(session), nil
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
}
