// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgerelay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

type Store struct {
	db      *database.PlatformDB
	dialect database.Dialect
	billing *billing.Service
	archive *knowledgearchive.Store
}

func New(db *database.PlatformDB, d database.Dialect, b *billing.Service, a *knowledgearchive.Store) *Store {
	return &Store{db: db, dialect: d, billing: b, archive: a}
}
func (s *Store) lock() string {
	if s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}
func (s *Store) clock() string {
	if s.dialect == database.DialectMySQL {
		return "CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)"
	}
	return "CAST((julianday('now')-2440587.5)*86400000 AS INTEGER)"
}

const liveOwner = tenantstore.EdgeLiveOwnerSQL

func (s *Store) available(ctx context.Context, tid string) error {
	if s.billing == nil {
		return ErrDenied
	}
	return s.billing.CheckResourceEntitlement(tenant.WithContext(ctx, tenant.Context{TenantID: tid}), "edge_relay", 1)
}
func (p Principal) ctx(ctx context.Context) context.Context {
	return tenant.WithContext(ctx, tenant.Context{TenantID: p.Tenant, ActorID: p.Owner})
}
func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, e := s.db.Raw().BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = fn(tx); e != nil {
		return e
	}
	return tx.Commit()
}
func (s *Store) List(ctx context.Context) ([]Device, error) {
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return nil, e
	}
	_, e = s.db.Raw().ExecContext(ctx, `UPDATE edge_relay_devices SET state='expired',claim_hash=NULL,pubkey=NULL,fence='',holder='',current_job='',lease_until=0,forward_kind='',forward_plan=NULL WHERE tenant_id=? AND state IN ('pending','claimed','active') AND (expires_ms<=`+s.clock()+" OR (state IN ('pending','claimed') AND claim_until<="+s.clock()+"))", tc.TenantID)
	if e != nil {
		return nil, e
	}
	if _, e = s.db.Raw().ExecContext(ctx, `DELETE FROM edge_request_nonces WHERE tenant_id=? AND expires_ms<=`+s.clock(), tc.TenantID); e != nil {
		return nil, e
	}
	if _, e = s.db.Raw().ExecContext(ctx, `UPDATE edge_history_jobs SET state='expired' WHERE tenant_id=? AND state IN ('queued','index_queued') AND
		(expires_ms<=`+s.clock()+` OR EXISTS(SELECT 1 FROM edge_relay_devices d WHERE d.tenant_id=edge_history_jobs.tenant_id AND d.id=edge_history_jobs.device_id AND d.state='expired'))`, tc.TenantID); e != nil {
		return nil, e
	}
	rows, e := s.db.Raw().QueryContext(ctx, `SELECT id,name,state,owner_id=?,generation,expires_ms,last_seen,pubkey FROM edge_relay_devices WHERE tenant_id=? ORDER BY created_ms DESC,id`, tc.ActorID, tc.TenantID)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Device{}
	for rows.Next() {
		var d Device
		var pk []byte
		if e := rows.Scan(&d.ID, &d.Name, &d.State, &d.Owned, &d.Generation, &d.Expires, &d.LastSeen, &pk); e != nil {
			return nil, e
		}
		if len(pk) == ed25519.PublicKeySize {
			d.Fingerprint = Hash(pk)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
func (s *Store) Pair(ctx context.Context, name string, days int, consent bool) (Pairing, error) {
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return Pairing{}, e
	}
	name = strings.TrimSpace(name)
	if !consent || days < 1 || days > 365 || name == "" || utf8.RuneCountInString(name) > 96 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return Pairing{}, ErrInput
	}
	if e = s.available(ctx, tc.TenantID); e != nil {
		return Pairing{}, e
	}
	var pair Pairing
	e = s.tx(ctx, func(tx *sql.Tx) error {
		var subject string
		e := tx.QueryRowContext(ctx, `SELECT i.subject FROM tenant_members m JOIN platform_users u ON u.id=m.user_id JOIN user_identities i ON i.user_id=u.id JOIN tenants t ON t.id=m.tenant_id
			WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND m.role IN ('tenant_owner','tenant_admin') AND t.status='active' AND u.status='active' AND i.provider='telegram_oidc'`+s.lock(), tc.TenantID, tc.ActorID).Scan(&subject)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrDenied
		}
		if e != nil {
			return e
		}
		tg, e := strconv.ParseInt(subject, 10, 64)
		if e != nil || tg <= 0 {
			return ErrDenied
		}
		var token [32]byte
		if _, e := rand.Read(token[:]); e != nil {
			return e
		}
		now := time.Now().UTC()
		pair = Pairing{Device: Device{ID: database.NewUUIDv7Hex(), Name: name, State: "pending", Owned: true, Generation: 1, Expires: now.Add(time.Duration(days) * 24 * time.Hour).UnixMilli()}, Code: base64.RawURLEncoding.EncodeToString(token[:]), Until: now.Add(PairTTL).UnixMilli()}
		sum := sha256.Sum256([]byte(pair.Code))
		_, e = tx.ExecContext(ctx, `INSERT INTO edge_relay_devices (id,tenant_id,owner_id,telegram_user_id,name,state,claim_hash,claim_until,expires_ms,created_ms) VALUES (?,?,?,?,?,'pending',?,?,?,?)`, pair.Device.ID, tc.TenantID, tc.ActorID, tg, name, sum[:], pair.Until, pair.Device.Expires, now.UnixMilli())
		return e
	})
	return pair, e
}
func (s *Store) Claim(ctx context.Context, id string, c Claim) (Info, error) {
	if !ID.MatchString(id) || len(c.Code) != 43 || len(c.Public) != ed25519.PublicKeySize || !ed25519.Verify(c.Public, PairProof(id, c.Code, c.Public), c.Proof) {
		return Info{}, ErrAuth
	}
	var info Info
	e := s.tx(ctx, func(tx *sql.Tx) error {
		var tid string
		var hash []byte
		e := tx.QueryRowContext(ctx, `SELECT d.tenant_id,d.id,d.generation,d.telegram_user_id,d.expires_ms,d.claim_hash FROM edge_relay_devices d WHERE d.id=? AND d.state='pending' AND d.claim_until>`+s.clock()+" AND d.expires_ms>"+s.clock()+" AND "+liveOwner+s.lock(), id).Scan(&tid, &info.Device, &info.Generation, &info.TelegramID, &info.Expires, &hash)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrAuth
		}
		if e != nil {
			return e
		}
		sum := sha256.Sum256([]byte(c.Code))
		if subtle.ConstantTimeCompare(hash, sum[:]) != 1 {
			return ErrAuth
		}
		info.State = "claimed"
		_, e = tx.ExecContext(ctx, `UPDATE edge_relay_devices SET state='claimed',claim_hash=NULL,pubkey=? WHERE tenant_id=? AND id=?`, c.Public, tid, id)
		return e
	})
	return info, e
}
func (s *Store) Confirm(ctx context.Context, id, fp string) error {
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return e
	}
	if len(fp) != 64 {
		return ErrInput
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		var pk []byte
		e := tx.QueryRowContext(ctx, `SELECT d.pubkey FROM edge_relay_devices d WHERE d.tenant_id=? AND d.owner_id=? AND d.id=? AND d.state='claimed' AND d.claim_until>`+s.clock()+" AND "+liveOwner+s.lock(), tc.TenantID, tc.ActorID, id).Scan(&pk)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		if Hash(pk) != fp {
			return ErrConflict
		}
		_, e = tx.ExecContext(ctx, `UPDATE edge_relay_devices SET state='active',claim_until=0 WHERE tenant_id=? AND id=?`, tc.TenantID, id)
		return e
	})
}
func (s *Store) Revoke(ctx context.Context, id string) error {
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return e
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		var owner, role string
		e := tx.QueryRowContext(ctx, `SELECT d.owner_id,m.role FROM edge_relay_devices d JOIN tenant_members m ON m.tenant_id=d.tenant_id JOIN tenants t ON t.id=d.tenant_id WHERE d.id=? AND d.tenant_id=? AND m.user_id=? AND m.status='active' AND t.status='active'`+s.lock(), id, tc.TenantID, tc.ActorID).Scan(&owner, &role)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrDenied
		}
		if e != nil {
			return e
		}
		if role != tenant.RoleTenantOwner && (role != tenant.RoleTenantAdmin || owner != tc.ActorID) {
			return ErrDenied
		}
		if _, e = tx.ExecContext(ctx, `UPDATE edge_relay_devices SET state='revoked',claim_hash=NULL,pubkey=NULL,fence='',holder='',current_job='',lease_until=0,forward_kind='',forward_plan=NULL WHERE tenant_id=? AND id=?`, tc.TenantID, id); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `DELETE FROM edge_request_nonces WHERE tenant_id=? AND device_id=?`, tc.TenantID, id); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `UPDATE edge_history_jobs SET state='cancelled' WHERE tenant_id=? AND device_id=? AND state IN ('queued','index_queued')`, tc.TenantID, id)
		return e
	})
}
func (s *Store) Authenticate(ctx context.Context, id, op string, h http.Header, raw []byte) (Principal, Info, error) {
	return s.authenticateDigest(ctx, id, op, h, Hash(raw))
}

// AuthenticateBodyHeader proves the signed digest before reading a large body.
// The caller must compare the digest against the bytes it receives.
func (s *Store) AuthenticateBodyHeader(ctx context.Context, id, op string, h http.Header) (Principal, Info, string, error) {
	values := h.Values(BodyDigestHeader)
	if len(values) != 1 || !bodyDigestPattern.MatchString(values[0]) {
		return Principal{}, Info{}, "", ErrAuth
	}
	p, info, err := s.authenticateDigest(ctx, id, op, h, values[0])
	return p, info, values[0], err
}

func (s *Store) authenticateDigest(ctx context.Context, id, op string, h http.Header, digest string) (Principal, Info, error) {
	if !ID.MatchString(id) {
		return Principal{}, Info{}, ErrAuth
	}
	var p Principal
	var i Info
	e := s.tx(ctx, func(tx *sql.Tx) error {
		var ms int64
		e := tx.QueryRowContext(ctx, `SELECT d.id,d.tenant_id,d.owner_id,d.telegram_user_id,d.generation,d.pubkey,d.state,d.expires_ms,`+s.clock()+` FROM edge_relay_devices d WHERE d.id=? AND d.expires_ms>`+s.clock()+" AND (d.state<>'claimed' OR d.claim_until>"+s.clock()+") AND "+liveOwner+s.lock(), id).Scan(&p.ID, &p.Tenant, &p.Owner, &p.TelegramID, &p.Generation, &p.Public, &i.State, &i.Expires, &ms)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrAuth
		}
		if e != nil {
			return e
		}
		if i.State != "active" && !((op == "hello" || op == "unlink") && i.State == "claimed") {
			return ErrAuth
		}
		nonce, e := verifyDigest(h, Prefix+id+"/"+op, p.Generation, digest, p.Public, time.UnixMilli(ms))
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `DELETE FROM edge_request_nonces WHERE tenant_id=? AND device_id=? AND expires_ms<=?`, p.Tenant, id, ms); e != nil {
			return e
		}
		var prior int
		e = tx.QueryRowContext(ctx, `SELECT 1 FROM edge_request_nonces WHERE tenant_id=? AND device_id=? AND nonce=?`, p.Tenant, id, nonce).Scan(&prior)
		if e == nil {
			return ErrAuth
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO edge_request_nonces (tenant_id,device_id,nonce,expires_ms) VALUES(?,?,?,?)`, p.Tenant, id, nonce, ms+(2*ClockSkew+time.Second).Milliseconds()); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `UPDATE edge_relay_devices SET last_seen=? WHERE tenant_id=? AND id=?`, ms, p.Tenant, id); e != nil {
			return e
		}
		i.Device, i.Generation, i.TelegramID = id, p.Generation, p.TelegramID
		return nil
	})
	return p, i, e
}
func (s *Store) Rotate(ctx context.Context, p Principal, r Rotation) error {
	if len(r.Public) != ed25519.PublicKeySize || bytes.Equal(r.Public, p.Public) || !ed25519.Verify(r.Public, RotateProof(p.ID, p.Generation, p.Public, r.Public), r.Proof) {
		return ErrAuth
	}
	q := `UPDATE edge_relay_devices AS d SET pubkey=?,generation=generation+1,holder='',fence='',current_job='',lease_until=0,forward_kind='',forward_plan=NULL WHERE d.tenant_id=? AND d.id=? AND d.generation=? AND d.state='active' AND d.expires_ms>` + s.clock() + " AND " + liveOwner
	res, e := s.db.Raw().ExecContext(ctx, q, r.Public, p.Tenant, p.ID, p.Generation)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if n != 1 && e == nil {
		return ErrConflict
	}
	return e
}

func (s *Store) Unlink(ctx context.Context, p Principal) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, e := tx.ExecContext(ctx, `UPDATE edge_relay_devices SET state='revoked',claim_hash=NULL,pubkey=NULL,fence='',holder='',current_job='',lease_until=0,forward_kind='',forward_plan=NULL WHERE tenant_id=? AND id=? AND generation=? AND state IN ('claimed','active')`, p.Tenant, p.ID, p.Generation)
		if e != nil {
			return e
		}
		if n, e := res.RowsAffected(); e != nil {
			return e
		} else if n != 1 {
			return ErrAuth
		}
		if _, e = tx.ExecContext(ctx, `DELETE FROM edge_request_nonces WHERE tenant_id=? AND device_id=?`, p.Tenant, p.ID); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, `UPDATE edge_history_jobs SET state='cancelled' WHERE tenant_id=? AND device_id=? AND state IN ('queued','index_queued')`, p.Tenant, p.ID)
		return e
	})
}
