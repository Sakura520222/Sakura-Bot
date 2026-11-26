// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package runtimeconfig

import (
	"context"
	"database/sql"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"os"
	"path/filepath"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

// ExportDeployment prepares a complete legacy rollback directory. Publish it
// only after the protected snapshots were written successfully.
func ExportDeployment(ctx context.Context, cfg *config.Config, db *database.PlatformDB, destination string) error {
	clean, err := filepath.Abs(destination)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(clean); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ring, err := KeyRing(cfg, cfg.IsSaaSMode())
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(clean), ".sakura-config-export-")
	if err != nil {
		return err
	}
	names := []struct{ namespace, path string }{{runtimeNamespace, "config.json"}, {summaryNamespace, ".last_summary_time.json"}, {pollNamespace, ".poll_regenerations.json"}}
	var written []string
	write := func(name string, data []byte) error {
		path := filepath.Join(tmp, name)
		written = append(written, path)
		return os.WriteFile(path, data, 0600)
	}
	defer func() {
		for _, path := range written {
			_ = os.Remove(path)
		}
		_ = os.Remove(tmp)
	}()
	ctx = legacyContext(ctx)
	tx, err := db.Scoped().BeginTenantTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, n := range names {
		row, err := tx.QueryRowContext(ctx, `SELECT payload FROM tenant_configs WHERE tenant_id=? AND namespace=?`, tenant.DefaultTenantID, n.namespace)
		if err != nil {
			return err
		}
		var encoded string
		if err = row.Scan(&encoded); errors.Is(err, sql.ErrNoRows) && n.namespace != runtimeNamespace {
			continue
		} else if err != nil {
			return err
		}
		doc := New(db.Scoped(), ring, database.DialectMySQL, nil)
		doc.namespace = n.namespace
		raw, err := ring.DecryptString(encoded, doc.scope())
		if err != nil {
			return err
		}
		payload := []byte(raw)
		if n.namespace == runtimeNamespace {
			var prompts map[string][]byte
			payload, prompts, err = config.LegacyPromptExport(payload)
			if err != nil {
				return err
			}
			for name, content := range prompts {
				if err := write(name, content); err != nil {
					return err
				}
			}
		}
		if err := write(n.path, payload); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return os.Rename(tmp, clean)
}
