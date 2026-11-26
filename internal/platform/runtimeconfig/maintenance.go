// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package runtimeconfig

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"os"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

// Maintain imports the initial default-tenant document, or writes its current
// permissions-protected rollback copy. The export never overwrites an existing file.
func Maintain(ctx context.Context, cfg *config.Config, db *database.PlatformDB, output string) error {
	ring, err := KeyRing(cfg, cfg.IsSaaSMode())
	if err != nil {
		return err
	}
	document := New(db.Scoped(), ring, database.DialectMySQL, nil)
	if output == "" {
		detach, err := cfg.AttachDocument(ctx, document)
		if err != nil {
			return err
		}
		detach()
		if !cfg.IsSaaSMode() || cfg.InPlaceSaaS() {
			_, _, err = StateDocuments(ctx, cfg, db, database.DialectMySQL)
		}
		return err
	}
	v, ok, err := document.ReadAfter(ctx, 0)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("runtime configuration has not been imported")
	}
	f, err := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(v.Payload)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		_ = os.Remove(output)
	}
	return err
}

var ErrConfigVersion = errors.New("当前配置版本已改变，请重新核对")

func Restore(ctx context.Context, cfg *config.Config, db *database.PlatformDB, version, expected int64) error {
	if version < 1 || expected < 1 {
		return ErrConfigVersion
	}
	ring, err := KeyRing(cfg, cfg.IsSaaSMode())
	if err != nil {
		return err
	}
	cache, err := sharedcache.Open(cfg)
	if err != nil {
		return err
	}
	defer cache.Close()
	doc := New(db.Scoped(), ring, database.DialectMySQL, cache)
	row, err := db.Scoped().QueryRowContext(legacyContext(ctx), `SELECT payload FROM runtime_config_history WHERE tenant_id=? AND namespace=? AND version=?`, tenant.DefaultTenantID, runtimeNamespace, version)
	if err != nil {
		return err
	}
	var sealed string
	if err = row.Scan(&sealed); errors.Is(err, sql.ErrNoRows) {
		return errors.New("指定历史版本未保留")
	} else if err != nil {
		return err
	}
	plain, err := ring.DecryptString(sealed, doc.scope())
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(plain)))
	decoder.UseNumber()
	var cfgMap map[string]any
	if err = decoder.Decode(&cfgMap); err != nil {
		return err
	}
	if err = config.ValidateConfig(cfgMap); err != nil {
		return err
	}
	_, err = doc.change(ctx, expected, func(current []byte) ([]byte, bool, error) {
		return []byte(plain), !bytes.Equal(current, []byte(plain)), nil
	})
	return err
}
