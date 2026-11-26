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
func StateDocuments(ctx context.Context, cfg *config.Config, db *database.PlatformDB, dialect database.Dialect) (summary, polls statejson.Store, err error) {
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
		_, err := d.Initialize(ctx, func() ([]byte, error) {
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
		return &stateDocument{doc: d}, nil
	}
	summary, err = open(summaryNamespace, ".last_summary_time.json")
	if err != nil {
		return nil, nil, err
	}
	polls, err = open(pollNamespace, ".poll_regenerations.json")
	return summary, polls, err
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
		var rec struct {
			Time string `json:"time"`
		}
		if err := json.Unmarshal(v, &rec); err != nil {
			if err := json.Unmarshal(v, &rec.Time); err != nil {
				return err
			}
		}
		at, err := time.Parse(time.RFC3339Nano, rec.Time)
		if err != nil {
			continue
		}
		q := `INSERT INTO summary_watermarks(tenant_id,channel_key,last_summary_at,updated_at) VALUES(?,?,?,?)`
		if dialect == database.DialectMySQL {
			q += " ON DUPLICATE KEY UPDATE last_summary_at=VALUES(last_summary_at),updated_at=VALUES(updated_at)"
		} else {
			q += " ON CONFLICT(tenant_id,channel_key) DO UPDATE SET last_summary_at=excluded.last_summary_at,updated_at=excluded.updated_at"
		}
		if _, err := tx.ExecContext(ctx, q, tenant.DefaultTenantID, k, at.UTC().Format("2006-01-02 15:04:05.000000"), time.Now().UTC().Format("2006-01-02 15:04:05.000000")); err != nil {
			return err
		}
	}
	return nil
}
