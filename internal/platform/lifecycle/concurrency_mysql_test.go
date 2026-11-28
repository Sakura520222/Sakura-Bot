// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package lifecycle

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type pausedTenantStorage struct {
	*storage.LocalFSStorage
	tenantID string
	entered  chan struct{}
	resume   chan struct{}
	attempts atomic.Int32
}

func (p *pausedTenantStorage) PurgeTenant(ctx context.Context) (bool, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return false, err
	}
	if tid == p.tenantID {
		if p.attempts.Add(1) == 1 {
			close(p.entered)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-p.resume:
		}
	}
	return p.LocalFSStorage.PurgeTenant(ctx)
}

func TestMySQLSlowTenantErasureDoesNotBlockOthers(t *testing.T) {
	db := openLifecycleMySQL(t)
	db.SetMaxOpenConns(1)
	a, slowID, _ := lifecycleTenant(t, db, "slow-erasure")
	b, nextID, _ := lifecycleTenant(t, db, "other-erasure")
	c, activeID, _ := lifecycleTenant(t, db, "active-tenant")
	local, err := storage.NewLocalFSStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	objects := &pausedTenantStorage{
		LocalFSStorage: local, tenantID: slowID, entered: make(chan struct{}), resume: make(chan struct{}),
	}
	s := New(database.NewPlatformDB(db), database.DialectMySQL, objects, "fixture", nil, "")
	const module, key = "community-media", "fixture-file"
	for _, scope := range []context.Context{a, b, c} {
		if _, err = objects.Put(scope, module, key, []byte("tenant-owned content"), "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.Schedule(a, slowID); err != nil {
		t.Fatal(err)
	}
	if err = s.Schedule(b, nextID); err != nil {
		t.Fatal(err)
	}
	due := func(ctx context.Context, tid string) {
		t.Helper()
		at := time.Now().Add(-time.Second).Unix()
		if _, err := db.ExecContext(ctx, `UPDATE tenant_erasure_jobs SET deadline=?,due_at=? WHERE tenant_id=?`, at, at, tid); err != nil {
			t.Fatal(err)
		}
	}
	due(t.Context(), slowID)

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- s.Run(ctx, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	defer func() {
		cancel()
		select {
		case err := <-stopped:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("lifecycle workers did not stop")
		}
	}()
	select {
	case <-objects.entered:
	case <-time.After(15 * time.Second):
		t.Fatal("first tenant never reached object erasure")
	}

	bound, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	due(bound, nextID)
	activeScope, err := tenant.RequireContext(c)
	if err != nil {
		t.Fatal(err)
	}
	exportID, err := s.RequestExport(tenant.WithContext(bound, activeScope))
	if err != nil {
		t.Fatal(err)
	}
	wait := func(ctx context.Context, query string, args ...any) {
		t.Helper()
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			var done bool
			if err := db.QueryRowContext(ctx, query, args...).Scan(&done); err != nil {
				t.Fatal(err)
			}
			if done {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal("independent lifecycle work did not finish")
			case <-tick.C:
			}
		}
	}
	started := time.Now()
	wait(bound, "SELECT NOT EXISTS(SELECT 1 FROM tenants WHERE id=?)", nextID)
	t.Logf("other tenant erased in %s while object storage for the first tenant was waiting", time.Since(started).Round(time.Millisecond))
	wait(bound, "SELECT EXISTS(SELECT 1 FROM tenant_exports WHERE tenant_id=? AND id=? AND state='ready')", activeID, exportID)
	var state, lease string
	if err := db.QueryRowContext(bound, "SELECT phase,lease_id FROM tenant_erasure_jobs WHERE tenant_id=?", slowID).Scan(&state, &lease); err != nil {
		t.Fatal(err)
	}
	if state != "objects" || lease == "" || objects.attempts.Load() != 1 {
		t.Fatalf("paused tenant lost its exclusive claim: phase=%s attempts=%d", state, objects.attempts.Load())
	}
	if _, err := objects.Get(a, module, key); err != nil {
		t.Fatalf("paused object was removed early: %v", err)
	}
	if _, err := objects.Get(b, module, key); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("completed tenant's object still accessible: %v", err)
	}
	close(objects.resume)
	finish, stopFinish := context.WithTimeout(ctx, 15*time.Second)
	defer stopFinish()
	wait(finish, "SELECT NOT EXISTS(SELECT 1 FROM tenants WHERE id=?)", slowID)
	if _, err := objects.Get(a, module, key); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("resumed tenant's object still accessible: %v", err)
	}
	if data, err := objects.Get(c, module, key); err != nil || string(data) != "tenant-owned content" {
		t.Fatalf("active tenant's object changed: %v", err)
	}
}

func TestMySQLErasureClaimSkipsLockedTenant(t *testing.T) {
	db := openLifecycleMySQL(t)
	db.SetMaxOpenConns(4)
	a, first, _ := lifecycleTenant(t, db, "locked-erasure")
	b, second, _ := lifecycleTenant(t, db, "claimable-erasure")
	s := New(database.NewPlatformDB(db), database.DialectMySQL, nil, "", nil, "")
	if err := s.Schedule(a, first); err != nil {
		t.Fatal(err)
	}
	if err := s.Schedule(b, second); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if _, err := db.Exec(`UPDATE tenant_erasure_jobs SET deadline=?, due_at=CASE WHEN tenant_id=? THEN ? ELSE ? END
		WHERE tenant_id IN (?,?)`, now-1, first, now-20, now-10, first, second); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var locked string
	if err = tx.QueryRowContext(t.Context(), "SELECT tenant_id FROM tenant_erasure_jobs WHERE tenant_id=? FOR UPDATE", first).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	j, ok, err := s.claimErase(ctx)
	if err != nil || !ok || j.tid != second || j.lease == "" {
		t.Fatalf("did not claim the independent tenant: %v %v %v", j.tid, ok, err)
	}
	_, ok, err = s.claimErase(ctx)
	if err != nil || ok {
		t.Fatalf("claimed the locked or already leased tenant: %v %v", ok, err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	j, ok, err = s.claimErase(ctx)
	if err != nil || !ok || j.tid != locked {
		t.Fatalf("did not claim the newly unlocked tenant: %v %v %v", j.tid, ok, err)
	}
}
