// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package wikispaces

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

type Domain struct {
	ID          string `json:"-"`
	SpaceID     string `json:"-"`
	TenantID    string `json:"-"`
	CommunityID string `json:"-"`
	Host        string `json:"host"`
	Slug        string `json:"slug"`
	VerifiedAt  int64  `json:"verified_at"`
}
type DomainSettings struct {
	Bound     *Domain `json:"bound"`
	Pending   string  `json:"pending,omitempty"`
	Record    string  `json:"record,omitempty"`
	Value     string  `json:"value,omitempty"`
	ExpiresAt int64   `json:"expires_at,omitempty"`
}

func DomainHost(raw string) (string, error) {
	host, err := idna.Lookup.ToASCII(strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), ".")))
	if err != nil || len(host) > 240 || strings.ContainsAny(host, "/*:@?#[]%") || net.ParseIP(host) != nil {
		return "", ErrInput
	}
	if _, err = publicsuffix.EffectiveTLDPlusOne(host); err != nil {
		return "", ErrInput
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", ErrInput
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", ErrInput
			}
		}
	}
	if suffix, icann := publicsuffix.PublicSuffix(host); !icann && !strings.Contains(suffix, ".") {
		return "", ErrInput
	}
	return host, nil
}
func domainSecret() string { var b [32]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func authorizedDomainManager(q state) bool {
	return q.role == tenant.RoleTenantOwner || q.role == tenant.RoleTenantAdmin
}
func (s *Store) DomainSettings(ctx context.Context, cid, space string) (v DomainSettings, err error) {
	err = s.with(ctx, cid, space, manage, false, func(q state) error {
		if !authorizedDomainManager(q) {
			return ErrForbidden
		}
		var d Domain
		e := q.scan(`SELECT hostname,verified_at FROM wiki_space_domains WHERE tenant_id=? AND space_id=?`, []any{q.tid, space}, &d.Host, &d.VerifiedAt)
		if e == nil {
			d.Slug = q.space.Slug
			v.Bound = &d
		} else if !errors.Is(e, ErrNotFound) {
			return e
		}
		e = q.scan(`SELECT hostname,proof,expires_at FROM wiki_space_domain_requests WHERE tenant_id=? AND space_id=? AND expires_at>UNIX_TIMESTAMP()`, []any{q.tid, space}, &v.Pending, &v.Value, &v.ExpiresAt)
		if errors.Is(e, ErrNotFound) {
			return nil
		}
		if e == nil {
			v.Record = "_sakura-wiki." + v.Pending
			v.Value = "sakura-wiki=" + v.Value
		}
		return e
	})
	return
}
func (s *Store) RequestDomain(ctx context.Context, cid, space, raw, central string) error {
	host, e := DomainHost(raw)
	if e != nil || host == central || strings.HasSuffix(central, "."+host) {
		return ErrInput
	}
	return s.with(ctx, cid, space, manage, true, func(q state) error {
		if !authorizedDomainManager(q) || !q.space.Enabled {
			return ErrForbidden
		}
		if e := s.bill.AdmitWikiDomain(ctx, q.TenantTx); e != nil {
			return e
		}
		return q.exec(`INSERT INTO wiki_space_domain_requests(space_id,tenant_id,community_id,hostname,proof,expires_at) VALUES(?,?,?,?,?,UNIX_TIMESTAMP()+86400) ON DUPLICATE KEY UPDATE hostname=VALUES(hostname),proof=VALUES(proof),expires_at=VALUES(expires_at)`, space, q.tid, cid, host, domainSecret())
	})
}
func (s *Store) VerifyDomain(ctx context.Context, cid, space string, lookup func(context.Context, string) ([]string, error)) error {
	v, e := s.DomainSettings(ctx, cid, space)
	if e != nil {
		return e
	}
	if v.Pending == "" {
		return ErrNotFound
	}
	check, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	records, e := lookup(check, v.Record+".")
	if e != nil || !slices.Contains(records, v.Value) {
		return ErrEvidence
	}
	return s.with(ctx, cid, space, manage, true, func(q state) error {
		if !authorizedDomainManager(q) || !q.space.Enabled {
			return ErrForbidden
		}
		if e := s.bill.AdmitWikiDomain(ctx, q.TenantTx); e != nil {
			return e
		}
		var proof string
		if e := q.scan(`SELECT proof FROM wiki_space_domain_requests WHERE tenant_id=? AND space_id=? AND hostname=? AND expires_at>UNIX_TIMESTAMP() FOR UPDATE`, []any{q.tid, space, v.Pending}, &proof); e != nil {
			return e
		}
		if "sakura-wiki="+proof != v.Value {
			return ErrConflict
		}
		var old string
		e := q.scan(`SELECT id FROM wiki_space_domains WHERE tenant_id=? AND space_id=?`, []any{q.tid, space}, &old)
		if e == nil {
			if e = q.exec(`DELETE FROM wiki_space_domains WHERE tenant_id=? AND id=?`, q.tid, old); e != nil {
				return e
			}
		} else if !errors.Is(e, ErrNotFound) {
			return e
		}
		if e := q.exec(`INSERT INTO wiki_space_domains(id,tenant_id,community_id,space_id,hostname,proof,verified_at,check_after) VALUES(?,?,?,?,?,?,UNIX_TIMESTAMP(),UNIX_TIMESTAMP()+86400)`, database.NewUUIDv7Hex(), q.tid, cid, space, v.Pending, proof); e != nil {
			return e
		}
		return q.exec(`DELETE FROM wiki_space_domain_requests WHERE tenant_id=? AND space_id=?`, q.tid, space)
	})
}
func (s *Store) RemoveDomain(ctx context.Context, cid, space string) error {
	return s.with(ctx, cid, space, manage, true, func(q state) error {
		if !authorizedDomainManager(q) {
			return ErrForbidden
		}
		if e := q.exec(`DELETE FROM wiki_space_domain_requests WHERE tenant_id=? AND space_id=?`, q.tid, space); e != nil {
			return e
		}
		return q.exec(`DELETE FROM wiki_space_domains WHERE tenant_id=? AND space_id=?`, q.tid, space)
	})
}

// DomainRegistered reports only whether the exact hostname is still bound.
// The binding reserves the hostname even if it is no longer eligible to serve Wiki.
func (s *Store) DomainRegistered(ctx context.Context, raw string) (bool, error) {
	host, err := DomainHost(raw)
	if err != nil {
		return false, nil
	}
	var registered bool
	//nolint:tenantsql // The globally unique hostname lookup returns only existence.
	err = s.db.Raw().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM wiki_space_domains WHERE hostname=?)`, host).Scan(&registered)
	return registered, err
}

// DomainByHost returns routing metadata for an eligible, published Wiki hostname.
func (s *Store) DomainByHost(ctx context.Context, raw string) (Domain, error) {
	var d Domain
	host, e := DomainHost(raw)
	if e != nil {
		return d, ErrNotFound
	}
	e = s.db.Raw().QueryRowContext(ctx, `SELECT d.id,d.tenant_id,d.community_id,d.space_id,d.hostname,s.slug,d.verified_at FROM wiki_space_domains d JOIN wiki_spaces s ON s.id=d.space_id AND s.tenant_id=d.tenant_id AND s.community_id=d.community_id JOIN tenants t ON t.id=d.tenant_id WHERE d.hostname=? AND d.verified_at>UNIX_TIMESTAMP()-2592000 AND s.enabled=TRUE AND s.deleted=FALSE AND t.status='active'`, host).Scan(&d.ID, &d.TenantID, &d.CommunityID, &d.SpaceID, &d.Host, &d.Slug, &d.VerifiedAt)
	if e != nil {
		return Domain{}, dbErr(e)
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: d.TenantID})
	if e = s.bill.CheckResourceEntitlement(ctx, "custom_domain", 1); e != nil {
		return Domain{}, e
	}
	return d, nil
}

// Keep the entitlement check and the final SQL check separate: the SQL also
// prevents a hostname reassignment between resolving the Host and using its ticket.
func (s *Store) currentDomain(ctx context.Context, d Domain) error {
	actual, e := s.DomainByHost(ctx, d.Host)
	if e != nil {
		return e
	}
	if actual.ID != d.ID || actual.TenantID != d.TenantID || actual.CommunityID != d.CommunityID || actual.SpaceID != d.SpaceID || actual.Host != d.Host || actual.Slug != d.Slug {
		return ErrForbidden
	}
	return nil
}

const liveDomainJoin = " JOIN wiki_spaces ws ON ws.id=d.space_id AND ws.tenant_id=d.tenant_id AND ws.community_id=d.community_id AND ws.enabled=TRUE AND ws.deleted=FALSE JOIN tenants tenant_status ON tenant_status.id=d.tenant_id AND tenant_status.status='active' "
const liveDomainMemberJoin = " JOIN platform_users u ON u.id=a.user_id AND u.status='active' JOIN tenant_members m ON m.tenant_id=a.tenant_id AND m.user_id=a.user_id AND m.status='active' "
const liveDomainWhere = " AND d.hostname=? AND d.verified_at>UNIX_TIMESTAMP()-2592000 "

func decodeProof(value string) ([]byte, error) {
	b, e := hex.DecodeString(value)
	if e != nil || len(b) != 32 {
		return nil, ErrInput
	}
	return b, nil
}

func (s *Store) RevokeDomainSession(ctx context.Context, d Domain, token string) error {
	digest, e := secretHash(token)
	if e != nil {
		return nil
	}
	_, e = s.db.Raw().ExecContext(ctx, `DELETE FROM wiki_domain_sessions WHERE tenant_id=? AND domain_id=? AND token_hash=?`, d.TenantID, d.ID, digest)
	return e
}
func secretHash(value string) ([]byte, error) {
	b, e := decodeProof(value)
	if e != nil {
		return nil, e
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// CanSelectDomainTenant verifies that the same user may choose the domain
// tenant. It issues no ticket and confers no reader or management access.
func (s *Store) CanSelectDomainTenant(ctx context.Context, d Domain, parent, challenge string) (bool, error) {
	if _, err := decodeProof(challenge); err != nil {
		return false, err
	}
	var allowed bool
	//nolint:tenantsql // Resolve a single target tenant for the same verified user, returning only existence.
	err := s.db.Raw().QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM wiki_space_domains d `+liveDomainJoin+`
		JOIN auth_sessions a ON a.id=? `+liveDomainMemberJoin+`
		JOIN tenants parent_tenant ON parent_tenant.id=a.tenant_id AND parent_tenant.status IN ('active','cooling')
		JOIN tenant_members target_member ON target_member.tenant_id=d.tenant_id AND target_member.user_id=a.user_id AND target_member.status='active'
		WHERE d.id=? AND d.tenant_id=? AND a.tenant_id<>d.tenant_id AND a.revoked_at IS NULL AND a.access_until>UTC_TIMESTAMP(6)
		`+liveDomainWhere+`)`, parent, d.ID, d.TenantID, d.Host).Scan(&allowed)
	return allowed, err
}

// IssueDomainTicket ties a 30 second code to a verified hostname, browser proof and live parent session.
func (s *Store) IssueDomainTicket(ctx context.Context, d Domain, parent, challenge string) (string, error) {
	if e := s.currentDomain(ctx, d); e != nil {
		return "", e
	}
	hash, e := decodeProof(challenge)
	if e != nil {
		return "", e
	}
	token := domainSecret()
	digest, _ := secretHash(token)
	if _, e = s.db.Raw().ExecContext(ctx, `DELETE FROM wiki_domain_tickets WHERE tenant_id=? AND expires_at<=UNIX_TIMESTAMP() LIMIT 32`, d.TenantID); e != nil {
		return "", e
	}
	res, e := s.db.Raw().ExecContext(ctx, `INSERT INTO wiki_domain_tickets(token_hash,domain_id,tenant_id,state_hash,session_id,expires_at)
 SELECT ?,d.id,d.tenant_id,?,a.id,UNIX_TIMESTAMP()+30 FROM wiki_space_domains d `+liveDomainJoin+` JOIN auth_sessions a ON a.id=? AND a.tenant_id=d.tenant_id `+liveDomainMemberJoin+` WHERE d.id=? AND d.tenant_id=? AND a.revoked_at IS NULL AND a.access_until>UTC_TIMESTAMP(6)`+liveDomainWhere, digest, hash, parent, d.ID, d.TenantID, d.Host)
	if e != nil {
		return "", e
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", ErrForbidden
	}
	return token, nil
}

// ExchangeDomainTicket consumes the ticket and creates a reader session in one transaction.
func (s *Store) ExchangeDomainTicket(ctx context.Context, d Domain, code, verifier string) (string, error) {
	if e := s.currentDomain(ctx, d); e != nil {
		return "", e
	}
	hash, e := secretHash(code)
	if e != nil {
		return "", e
	}
	proof, e := secretHash(verifier)
	if e != nil {
		return "", e
	}
	if _, e = s.db.Raw().ExecContext(ctx, `DELETE FROM wiki_domain_sessions WHERE tenant_id=? AND expires_at<=UNIX_TIMESTAMP() LIMIT 32`, d.TenantID); e != nil {
		return "", e
	}
	tx, e := s.db.Raw().BeginTx(ctx, nil)
	if e != nil {
		return "", e
	}
	defer tx.Rollback()
	var parent string
	e = tx.QueryRowContext(ctx, `SELECT k.session_id FROM wiki_domain_tickets k JOIN wiki_space_domains d ON d.id=k.domain_id AND d.tenant_id=k.tenant_id `+liveDomainJoin+` JOIN auth_sessions a ON a.id=k.session_id AND a.tenant_id=k.tenant_id `+liveDomainMemberJoin+` WHERE k.token_hash=? AND k.tenant_id=? AND k.domain_id=? AND k.state_hash=? AND k.expires_at>UNIX_TIMESTAMP() AND a.revoked_at IS NULL AND a.refresh_until>UTC_TIMESTAMP(6)`+liveDomainWhere+" FOR UPDATE", hash, d.TenantID, d.ID, proof, d.Host).Scan(&parent)
	if e != nil {
		return "", dbErr(e)
	}
	if _, e = tx.ExecContext(ctx, `DELETE FROM wiki_domain_tickets WHERE token_hash=? AND tenant_id=?`, hash, d.TenantID); e != nil {
		return "", e
	}
	token := domainSecret()
	digest, _ := secretHash(token)
	if _, e = tx.ExecContext(ctx, `INSERT INTO wiki_domain_sessions(token_hash,domain_id,tenant_id,session_id,expires_at) VALUES(?,?,?,?,UNIX_TIMESTAMP()+3600)`, digest, d.ID, d.TenantID, parent); e != nil {
		return "", e
	}
	return token, tx.Commit()
}
func (s *Store) DomainReader(ctx context.Context, d Domain, token string) (tenant.Context, error) {
	if e := s.currentDomain(ctx, d); e != nil {
		return tenant.Context{}, e
	}
	digest, e := secretHash(token)
	if e != nil {
		return tenant.Context{}, ErrForbidden
	}
	var user string
	e = s.db.Raw().QueryRowContext(ctx, `SELECT a.user_id FROM wiki_domain_sessions ds JOIN wiki_space_domains d ON d.id=ds.domain_id AND d.tenant_id=ds.tenant_id `+liveDomainJoin+` JOIN auth_sessions a ON a.id=ds.session_id AND a.tenant_id=ds.tenant_id `+liveDomainMemberJoin+` WHERE ds.tenant_id=? AND ds.domain_id=? AND ds.token_hash=? AND ds.expires_at>UNIX_TIMESTAMP() AND a.revoked_at IS NULL AND a.refresh_until>UTC_TIMESTAMP(6)`+liveDomainWhere, d.TenantID, d.ID, digest, d.Host).Scan(&user)
	if errors.Is(e, sql.ErrNoRows) {
		return tenant.Context{}, ErrForbidden
	}
	if e != nil {
		return tenant.Context{}, e
	}
	return tenant.Context{TenantID: d.TenantID, CommunityID: d.CommunityID, ActorID: user}, nil
}
