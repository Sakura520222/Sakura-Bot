// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mediaassets

import (
	"context"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// StageForwarding reserves storage before writing a private attachment. An
// interrupted or superseded transfer remains staging and is collected later.
func (s *Store) StageForwarding(ctx context.Context, community, name string, data []byte) (Asset, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return Asset{}, err
	}
	if !idRE.MatchString(community) || len(data) == 0 || len(data) > storage.MaxForwardingMediaBytes {
		return Asset{}, ErrInvalid
	}
	name = strings.TrimSpace(path.Base(strings.ReplaceAll(name, "\\", "/")))
	runes := []rune(name)
	if name == "." || name == ".." || name == "/" || name == "" || strings.IndexFunc(name, unicode.IsControl) >= 0 || len(runes) > 160 {
		name = "attachment.bin"
	}
	a := newAsset(tid, community, storage.ForwardingMediaModule, database.NewUUIDv7Hex(), name, http.DetectContentType(data), data, s.backend)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Asset{}, err
	}
	defer tx.Rollback()
	var active string
	err = tx.QueryRowContext(ctx, `SELECT t.id FROM tenants t JOIN communities c ON c.tenant_id=t.id
 WHERE c.id=? AND c.tenant_id=? AND t.status='active'`+s.lock(), community, tid).Scan(&active)
	if err != nil {
		return Asset{}, err
	}
	if s.bill != nil {
		if err = s.bill.AdmitStorage(ctx, tx, a.Size); err != nil {
			return Asset{}, err
		}
	}
	if err = insert(ctx, tx, a); err != nil {
		return Asset{}, err
	}
	if err = tx.Commit(); err != nil {
		return Asset{}, err
	}
	if err = s.write(ctx, a, data); err != nil {
		return Asset{}, err
	}
	return a, nil
}

// AttachForwarding publishes the object with the transaction that records its
// mapping. The ordinary community download and list routes use another module.
func (s *Store) AttachForwarding(ctx context.Context, tx *database.TenantTx, community string, a Asset) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if a.tenantID != tid || a.communityID != community || a.module != storage.ForwardingMediaModule || a.backend != s.backend {
		return ErrInvalid
	}
	res, err := tx.ExecContext(ctx, `UPDATE media_objects SET status='active',due_ms=? WHERE tenant_id=? AND community_id=? AND module=?
 AND id=? AND object_id=? AND status='staging' AND due_ms>?`, time.Now().Add(time.Minute).UnixMilli(), tid, community, a.module, a.ID, a.key, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrConflict
	}
	return nil
}

func (s *Store) ForwardingAsset(ctx context.Context, community, id string) (Asset, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return Asset{}, err
	}
	return assetRow(s.db.QueryRowContext(ctx, "SELECT "+columns+" FROM media_objects WHERE tenant_id=? AND community_id=? AND module=? AND id=? AND status='active'", tid, community, storage.ForwardingMediaModule, id))
}

func (s *Store) ReadForwarding(ctx context.Context, a Asset) ([]byte, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	if tid != a.tenantID || a.module != storage.ForwardingMediaModule || a.status != "active" {
		return nil, ErrNotFound
	}
	return s.read(ctx, a)
}
