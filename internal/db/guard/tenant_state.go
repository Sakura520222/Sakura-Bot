// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package guard

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/guardstate"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func (r *Repository) initializeTenantState(ctx context.Context) error {
	conn, e := r.DB.Conn(ctx)
	if e != nil {
		return e
	}
	defer conn.Close()
	for _, ddl := range guardstate.Tables() {
		if _, e = conn.ExecContext(ctx, ddl); e != nil {
			return e
		}
	}
	for _, record := range []guardstate.Record{guardstate.Blocks, guardstate.Exemptions, guardstate.Drafts, guardstate.Presence} {
		if e = database.EnsureColumn(ctx, conn, record.Legacy, "tenant_id", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '"+tenant.DefaultTenantID+"'"); e != nil {
			return e
		}
	}
	if e = database.EnsureColumn(ctx, conn, "moderation_cases", "tenant_id", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '"+tenant.DefaultTenantID+"'"); e != nil {
		return e
	}
	if e = database.EnsureColumn(ctx, conn, "moderation_cases", "community_id", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '"+tenant.DefaultCommunityID+"'"); e != nil {
		return e
	}
	if e = database.EnsureColumn(ctx, conn, "moderation_appeals", "tenant_id", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '"+tenant.DefaultTenantID+"'"); e != nil {
		return e
	}
	_, e = conn.ExecContext(ctx, `INSERT INTO guard_legacy_namespaces(tenant_id) VALUES(?) ON DUPLICATE KEY UPDATE tenant_id=VALUES(tenant_id)`, tenant.DefaultTenantID)
	return e
}
func (s *Store) writeState(ctx context.Context, f func(*Store) error) error {
	if s.tx != nil {
		return f(s)
	}
	return s.Atomic(ctx, f)
}
func (s *Store) putState(ctx context.Context, record guardstate.Record, cols, update string, args ...any) error {
	scope := guardstate.FromLegacyContext(ctx)
	return s.writeState(ctx, func(s *Store) error { return scope.Put(ctx, s.runner(), record, true, cols, update, args...) })
}
func (s *Store) changeState(ctx context.Context, record guardstate.Record, set string, values []any, where string, keys ...any) (int64, error) {
	scope := guardstate.FromLegacyContext(ctx)
	var n int64
	e := s.writeState(ctx, func(s *Store) error {
		var e error
		n, e = scope.Change(ctx, s.runner(), record, true, set, values, where, keys...)
		return e
	})
	return n, e
}
func (s *Store) readState(ctx context.Context, record guardstate.Record, fields, where string, args ...any) (Row, error) {
	scope := guardstate.FromLegacyContext(ctx)
	if scope.Tenant == "" || record.Community && scope.Community == "" {
		return nil, tenant.ErrMissingTenantContext
	}
	legacy := scope.OriginalFor(record)
	table := record.Table
	if legacy {
		table = record.Legacy
	}
	predicate, bound := scope.Where(record, legacy)
	row, e := s.One(ctx, "SELECT "+fields+" FROM "+table+" WHERE "+predicate+" AND "+where, append(bound, args...)...)
	if e != nil || row != nil || !legacy {
		return row, e
	}
	predicate, bound = scope.Where(record, false)
	return s.One(ctx, "SELECT "+fields+" FROM "+record.Table+" WHERE "+predicate+" AND legacy_mirrored=FALSE AND "+where, append(bound, args...)...)
}
func subjectLock(ctx context.Context, kind string, id int64) string {
	original := fmt.Sprintf("sakura_guard:%s:%d", kind, id)
	scope := guardstate.FromLegacyContext(ctx)
	if scope.Tenant == tenant.DefaultTenantID {
		return original
	}
	sum := sha256.Sum256([]byte(scope.Tenant + ":" + original))
	return fmt.Sprintf("sakura_guard:t:%x", sum[:20])
}
