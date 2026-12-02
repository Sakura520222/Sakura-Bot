// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package runtimeconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/statejson"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/summary"
)

const summaryNamespace = "legacy_summary_state_v1"
const pollNamespace = "legacy_poll_state_v1"

type stateDocument struct{ doc *Document }

func (s *stateDocument) Read() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d, ok, err := s.doc.ReadAfter(ctx, 0)
	if err == nil && !ok {
		err = errors.New("stored state is missing")
	}
	return d.Payload, err
}
func (s *stateDocument) Change(edit func([]byte) ([]byte, bool, error)) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.doc.Change(ctx, edit)
	return err
}
func StateDocuments(ctx context.Context, cfg *config.Config, db *database.PlatformDB, dialect database.Dialect) (summaries, polls statejson.Store, err error) {
	if !cfg.UsesDatabaseConfig() {
		return nil, nil, nil
	}
	keys, err := KeyRing(cfg, cfg.IsSaaSMode())
	if err != nil {
		return nil, nil, err
	}
	open := func(namespace, file string) (statejson.Store, error) {
		d := New(db.Scoped(), keys, dialect, nil)
		d.namespace = namespace
		current, err := d.Initialize(ctx, func() ([]byte, error) {
			b, err := os.ReadFile(filepath.Join(cfg.DataDirectory(), file))
			if errors.Is(err, os.ErrNotExist) {
				return []byte("{}"), nil
			}
			if err != nil {
				return nil, err
			}
			if len(bytes.TrimSpace(b)) == 0 {
				return []byte("{}"), nil
			}
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(b, &obj); err != nil || obj == nil {
				return nil, errors.New("invalid state import: " + file)
			}
			return b, nil
		})
		if err != nil {
			return nil, err
		}
		if namespace == summaryNamespace {
			if err := d.repairLegacyWatermarks(ctx, current); err != nil {
				return nil, err
			}
		}
		return &stateDocument{doc: d}, nil
	}
	summaries, err = open(summaryNamespace, ".last_summary_time.json")
	if err != nil {
		return nil, nil, err
	}
	polls, err = open(pollNamespace, ".poll_regenerations.json")
	return summaries, polls, err
}

// Keep the queryable timestamp alongside the complete compatibility document.
// Telegram message IDs and per-channel exclusion lists remain in the encrypted snapshot.
func projectWatermarks(ctx context.Context, tx *database.TenantTx, previous, next []byte, dialect database.Dialect) error {
	var old, current map[string]json.RawMessage
	if err := json.Unmarshal(previous, &old); err != nil {
		return err
	}
	if err := json.Unmarshal(next, &current); err != nil {
		return err
	}
	for key := range old {
		if _, ok := current[key]; !ok {
			if _, err := tx.ExecContext(ctx, `DELETE FROM summary_watermarks WHERE tenant_id=? AND channel_key=?`, tenant.DefaultTenantID, key); err != nil {
				return err
			}
		}
	}
	for k, v := range current {
		if bytes.Equal(v, old[k]) {
			continue
		}
		rawTime, err := watermarkTimestamp(v)
		if err != nil {
			return err
		}
		at, err := summary.ParseStateTimestamp(rawTime)
		if err != nil {
			continue
		}
		if err := writeProjectedWatermark(ctx, tx, dialect, k, at, false); err != nil {
			return err
		}
	}
	return nil
}

func watermarkTimestamp(raw json.RawMessage) (string, error) {
	var entry struct {
		Time string `json:"time"`
	}
	if err := json.Unmarshal(raw, &entry); err == nil {
		return entry.Time, nil
	}
	var at string
	err := json.Unmarshal(raw, &at)
	return at, err
}

func writeProjectedWatermark(ctx context.Context, tx *database.TenantTx, dialect database.Dialect, key string, at time.Time, missingOnly bool) error {
	q := `INSERT INTO summary_watermarks(tenant_id,channel_key,last_summary_at,updated_at) VALUES(?,?,?,?)`
	switch {
	case dialect == database.DialectMySQL && missingOnly:
		q += " ON DUPLICATE KEY UPDATE channel_key=summary_watermarks.channel_key"
	case dialect == database.DialectMySQL:
		q += " ON DUPLICATE KEY UPDATE last_summary_at=VALUES(last_summary_at),updated_at=VALUES(updated_at)"
	case missingOnly:
		q += " ON CONFLICT(tenant_id,channel_key) DO NOTHING"
	default:
		q += " ON CONFLICT(tenant_id,channel_key) DO UPDATE SET last_summary_at=excluded.last_summary_at,updated_at=excluded.updated_at"
	}
	const sqlTime = "2006-01-02 15:04:05.000000"
	_, err := tx.ExecContext(ctx, q, tenant.DefaultTenantID, key, at.UTC().Format(sqlTime), time.Now().UTC().Format(sqlTime))
	return err
}

func legacyWatermarks(raw []byte) (map[string]time.Time, error) {
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	var legacy map[string]time.Time
	for key, value := range entries {
		rawTime, err := watermarkTimestamp(value)
		if err != nil {
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, rawTime); err == nil {
			continue
		}
		if at, err := summary.ParseStateTimestamp(rawTime); err == nil {
			if legacy == nil {
				legacy = make(map[string]time.Time)
			}
			legacy[key] = at
		}
	}
	return legacy, nil
}

// repairLegacyWatermarks fills only rows skipped by the old RFC3339-only importer.
func (d *Document) repairLegacyWatermarks(ctx context.Context, current config.VersionedDocument) error {
	legacy, err := legacyWatermarks(current.Payload)
	if err != nil || len(legacy) == 0 {
		return err
	}
	ctx = legacyContext(ctx)
	return d.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		q := `SELECT version,payload FROM tenant_configs WHERE tenant_id=? AND namespace=?`
		if d.dialect == database.DialectMySQL {
			q += " FOR UPDATE"
		}
		row, err := tx.QueryRowContext(ctx, q, tenant.DefaultTenantID, d.namespace)
		if err != nil {
			return err
		}
		var version int64
		var payload string
		if err := row.Scan(&version, &payload); err != nil {
			return err
		}
		if version != current.Version {
			plain, err := d.ring.DecryptString(payload, d.scope())
			if err != nil {
				return err
			}
			legacy, err = legacyWatermarks([]byte(plain))
			if err != nil {
				return err
			}
		}
		for key, at := range legacy {
			if err := writeProjectedWatermark(ctx, tx, d.dialect, key, at, true); err != nil {
				return err
			}
		}
		return nil
	})
}
