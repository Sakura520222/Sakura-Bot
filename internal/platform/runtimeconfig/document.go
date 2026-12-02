// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package runtimeconfig

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const runtimeNamespace = "runtime_config_v1"
const deploymentEnvironmentNamespace = "deployment_environment_v1"
const merchantEnvironmentNamespace = "merchant_environment_v1"

type Document struct {
	namespace string
	db        *database.ScopedDB
	ring      *crypto.KeyRing
	dialect   database.Dialect
	redis     *sharedcache.Store
}

func New(db *database.ScopedDB, ring *crypto.KeyRing, dialect database.Dialect, redis *sharedcache.Store) *Document {
	return &Document{namespace: runtimeNamespace, db: db, ring: ring, dialect: dialect, redis: redis}
}

func NewDeploymentEnvironment(db *database.ScopedDB, ring *crypto.KeyRing, dialect database.Dialect) *Document {
	return &Document{namespace: deploymentEnvironmentNamespace, db: db, ring: ring, dialect: dialect}
}

func NewMerchantEnvironment(db *database.ScopedDB, ring *crypto.KeyRing, dialect database.Dialect) *Document {
	return &Document{namespace: merchantEnvironmentNamespace, db: db, ring: ring, dialect: dialect}
}

// AttachExistingDeploymentEnvironment serves one-off commands, which can also
// run while the legacy bootstrap file is still authoritative.
func AttachExistingDeploymentEnvironment(ctx context.Context, cfg *config.Config, db *database.ScopedDB, ring *crypto.KeyRing, dialect database.Dialect) (func(), error) {
	if !cfg.InPlaceSaaS() || cfg.DeploymentEnvironmentEnabled() {
		return func() {}, nil
	}
	store := NewDeploymentEnvironment(db, ring, dialect)
	if _, exists, err := store.ReadAfter(ctx, 0); err != nil {
		return nil, err
	} else if !exists {
		return func() {}, nil
	}
	return cfg.AttachDeploymentEnvironment(ctx, store)
}

// This compatibility document belongs to the deployment's original tenant.
// Hosted tenant rules, media, credentials and workflows have their own scoped stores.
func legacyContext(ctx context.Context) context.Context {
	return tenant.WithContext(ctx, tenant.Context{TenantID: tenant.DefaultTenantID, ActorID: "runtime"})
}
func (d *Document) scope() crypto.AADScope {
	return crypto.AADScope{TenantID: tenant.DefaultTenantID, ResourceType: "tenant_config", ResourceID: d.namespace}
}
func (d *Document) ReadAfter(ctx context.Context, version int64) (config.VersionedDocument, bool, error) {
	ctx = legacyContext(ctx)
	row, err := d.db.QueryRowContext(ctx, `SELECT version,payload FROM tenant_configs WHERE tenant_id=? AND namespace=? AND version>?`, tenant.DefaultTenantID, d.namespace, version)
	if err != nil {
		return config.VersionedDocument{}, false, err
	}
	var value config.VersionedDocument
	var encoded string
	if err = row.Scan(&value.Version, &encoded); errors.Is(err, sql.ErrNoRows) {
		return value, false, nil
	} else if err != nil {
		return value, false, err
	}
	plain, err := d.ring.DecryptString(encoded, d.scope())
	value.Payload = []byte(plain)
	return value, err == nil, err
}
func (d *Document) Initialize(ctx context.Context, seed func() ([]byte, error)) (config.VersionedDocument, error) {
	v, found, err := d.ReadAfter(ctx, 0)
	if err != nil || found {
		return v, err
	}
	tctx := legacyContext(ctx)
	err = d.db.WithTenantTx(tctx, nil, func(tx *database.TenantTx) error {
		lock := `SELECT id AS tenant_id FROM tenants WHERE id=?`
		if d.dialect == database.DialectMySQL {
			lock += " FOR UPDATE"
		}
		row, err := tx.QueryRowContext(tctx, lock, tenant.DefaultTenantID)
		if err != nil {
			return err
		}
		var id string
		if err = row.Scan(&id); err != nil {
			return err
		}
		row, err = tx.QueryRowContext(tctx, `SELECT version FROM tenant_configs WHERE tenant_id=? AND namespace=?`, tenant.DefaultTenantID, d.namespace)
		if err != nil {
			return err
		}
		var version int64
		if err = row.Scan(&version); err == nil {
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		raw, err := seed()
		if err != nil {
			return err
		}
		sealed, err := d.ring.EncryptString(string(raw), d.scope())
		if err != nil {
			return err
		}
		now := time.Now().UTC().Format("2006-01-02 15:04:05.000000")
		if _, err = tx.ExecContext(tctx, `INSERT INTO tenant_configs (tenant_id,namespace,version,payload,updated_by,created_at,updated_at) VALUES(?,?,1,?,'runtime_import',?,?)`,
			tenant.DefaultTenantID, d.namespace, sealed, now, now); err != nil {
			return err
		}
		if d.namespace == summaryNamespace {
			return projectWatermarks(tctx, tx, []byte("{}"), raw, d.dialect)
		}
		return nil
	})
	if err != nil {
		return v, err
	}
	v, found, err = d.ReadAfter(ctx, 0)
	if err == nil && !found {
		err = errors.New("runtime configuration was not persisted")
	}
	return v, err
}
func (d *Document) Change(ctx context.Context, transform func([]byte) ([]byte, bool, error)) (config.VersionedDocument, error) {
	return d.change(ctx, 0, transform)
}

func (d *Document) ChangeAt(ctx context.Context, expected int64, transform func([]byte) ([]byte, bool, error)) (config.VersionedDocument, error) {
	return d.change(ctx, expected, transform)
}
func (d *Document) change(ctx context.Context, expected int64, transform func([]byte) ([]byte, bool, error)) (config.VersionedDocument, error) {
	ctx = legacyContext(ctx)
	var out config.VersionedDocument
	var modified bool
	err := d.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		q := `SELECT version,payload FROM tenant_configs WHERE tenant_id=? AND namespace=?`
		if d.dialect == database.DialectMySQL {
			q += " FOR UPDATE"
		}
		row, err := tx.QueryRowContext(ctx, q, tenant.DefaultTenantID, d.namespace)
		if err != nil {
			return err
		}
		var old string
		if err = row.Scan(&out.Version, &old); err != nil {
			return err
		}
		if expected > 0 && out.Version != expected {
			return ErrConfigVersion
		}
		plain, err := d.ring.DecryptString(old, d.scope())
		if err != nil {
			return err
		}
		out.Payload = []byte(plain)
		data, changed, err := transform(out.Payload)
		if err != nil || !changed {
			return err
		}
		sealed, err := d.ring.EncryptString(string(data), d.scope())
		if err != nil {
			return err
		}
		now := time.Now().UTC().Format("2006-01-02 15:04:05.000000")
		history := d.namespace == runtimeNamespace || d.namespace == deploymentEnvironmentNamespace || d.namespace == merchantEnvironmentNamespace
		if history {
			if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_config_history (tenant_id,namespace,version,payload,changed_at) VALUES(?,?,?,?,?)`, tenant.DefaultTenantID, d.namespace, out.Version, old, now); err != nil {
				return err
			}
		}

		res, err := tx.ExecContext(ctx, `UPDATE tenant_configs SET payload=?,version=version+1,updated_by='runtime',updated_at=? WHERE tenant_id=? AND namespace=? AND version=?`, sealed, now, tenant.DefaultTenantID, d.namespace, out.Version)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("runtime version changed")
		}
		out.Version++
		out.Payload = data
		modified = true
		if d.namespace == summaryNamespace {
			return projectWatermarks(ctx, tx, []byte(plain), data, d.dialect)
		}
		if !history {
			return nil
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM runtime_config_history WHERE tenant_id=? AND namespace=? AND version<?`, tenant.DefaultTenantID, d.namespace, out.Version-20)
		return err
	})
	if err == nil && modified && d.redis != nil {
		publish, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		// The committed document is authoritative; polling catches a missed broadcast.
		_ = d.redis.Notify(publish, d.namespace)
	}
	return out, err
}
func Attach(ctx context.Context, cfg *config.Config, db *database.PlatformDB, dialect database.Dialect, redis *sharedcache.Store) (func(), error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Env.Get("SAKURA_CONFIG_BACKEND"))) {
	case "", "auto", "mysql":
	case "file":
		if cfg.IsSaaSMode() {
			return nil, errors.New("SaaS requires MySQL runtime configuration")
		}
	default:
		return nil, errors.New("unknown SAKURA_CONFIG_BACKEND")
	}
	if !cfg.UsesDatabaseConfig() {
		return func() {}, nil
	}
	keys, err := KeyRing(cfg, cfg.IsSaaSMode())
	if err != nil {
		return nil, err
	}
	store := New(db.Scoped(), keys, dialect, redis)
	detachEnv := func() {}
	detachMerchant := func() {}
	if cfg.InPlaceSaaS() {
		environment := NewDeploymentEnvironment(db.Scoped(), keys, dialect)
		detachEnv, err = cfg.AttachDeploymentEnvironment(ctx, environment)
		if err != nil {
			return nil, err
		}
		merchant := NewMerchantEnvironment(db.Scoped(), keys, dialect)
		detachMerchant, err = cfg.AttachMerchantEnvironment(ctx, merchant)
		if err != nil {
			detachEnv()
			return nil, err
		}
	}
	detach, err := cfg.AttachDocument(ctx, store)
	if err != nil {
		detachMerchant()
		detachEnv()
		return nil, err
	}
	if cfg.InPlaceSaaS() {
		err = cfg.UnifyAISettings()
		if err == nil {
			err = cfg.RetireDeploymentAISettings(ctx)
		}
		if err != nil {
			detach()
			detachMerchant()
			detachEnv()
			return nil, err
		}
	}
	running, cancel := context.WithCancel(ctx)
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	subDone := make(chan struct{})
	go func() {
		defer close(subDone)
		redis.Watch(running, runtimeNamespace, func() {
			select {
			case wake <- struct{}{}:
			default:
			}
		})
	}()
	go func() {
		defer close(done)
		period := time.Second
		if redis != nil {
			period = 5 * time.Second
		}
		timer := time.NewTicker(period)
		defer timer.Stop()
		var nextWarning time.Time
		for {
			select {
			case <-running.Done():
				return
			case <-timer.C:
			case <-wake:
			}
			read, stop := context.WithTimeout(running, 3*time.Second)
			err := cfg.RefreshDocument(read)
			stop()
			if err != nil && running.Err() == nil && time.Now().After(nextWarning) {
				slog.Warn("读取共享运行配置失败，保留最近已验证的版本")
				nextWarning = time.Now().Add(time.Minute)
			}
		}
	}()
	return func() {
		cancel()
		<-done
		<-subDone
		detach()
		detachMerchant()
		detachEnv()
	}, nil
}
