// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package integrations

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	ErrCapacity    = errors.New("外部集成数量已达上限")
	ErrInvalid     = errors.New("集成设置无效")
	ErrDenied      = errors.New("集成凭据或成员授权无效")
	ErrScope       = errors.New("此密钥没有请求的权限")
	ErrLimited     = errors.New("社区 API 调用频率已达上限")
	ErrUnavailable = errors.New("Webhook 加密密钥尚未配置")
)
var publicID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var Scopes = []string{"assets.read", "workflows.read", "workflows.run"}
var Topics = []string{"chat.bound", "archive.message", "archive.removed"}

type Service struct {
	db                *database.PlatformDB
	dialect           database.Dialect
	ring              *crypto.KeyRing
	http              *http.Client
	now               func() time.Time
	keyRPM, tenantRPM int
}

func New(db *database.PlatformDB, dialect database.Dialect, ring *crypto.KeyRing) *Service {
	return &Service{db: db, dialect: dialect, ring: ring, http: netpolicy.NewPublicHTTPClient(8*time.Second, nil), now: time.Now, keyRPM: 120, tenantRPM: 600}
}
func (s *Service) lock() string {
	if s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}
func randomSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

type Credential struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Scopes  []string `json:"scopes"`
	Expires int64    `json:"expires_at"`
}
type Hook struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Topic    string `json:"topic"`
	Endpoint string `json:"endpoint"`
}
type Delivery struct {
	ID       string `json:"id"`
	HookID   string `json:"hook_id"`
	Topic    string `json:"topic"`
	State    string `json:"state"`
	Attempts int    `json:"attempts"`
	HTTP     int    `json:"response_code"`
	Updated  int64  `json:"updated_at"`
}
type Settings struct {
	Keys           []Credential `json:"keys"`
	Hooks          []Hook       `json:"hooks"`
	Deliveries     []Delivery   `json:"deliveries"`
	HooksAvailable bool         `json:"hooks_available"`
}

const membershipSQL = `SELECT m.role,COALESCE(g.role,'') FROM tenant_members m
 JOIN platform_users u ON u.id=m.user_id AND u.status='active' JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
 JOIN communities c ON c.id=? AND c.tenant_id=m.tenant_id LEFT JOIN team_community_grants g ON g.user_id=m.user_id AND g.tenant_id=m.tenant_id AND g.community_id=c.id
 WHERE m.tenant_id=? AND m.user_id=? AND m.status='active'`

func (s *Service) manager(ctx context.Context, tid, cid, actor string) error {
	var role, communityRole string
	row, err := s.db.Scoped().QueryRowContext(ctx, membershipSQL, cid, tid, actor)
	if err != nil {
		return err
	}
	if err = row.Scan(&role, &communityRole); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		return err
	}
	if role == tenant.RoleTenantOwner || role == tenant.RoleTenantAdmin || role == tenant.RoleCommunityMember && communityRole == tenant.RoleCommunityAdmin {
		return nil
	}
	return ErrDenied
}
func (s *Service) scope(ctx context.Context, cid string) (tenant.Context, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return tc, err
	}
	return tc, s.manager(ctx, tc.TenantID, cid, tc.ActorID)
}

func (s *Service) Settings(ctx context.Context, cid string) (Settings, error) {
	out := Settings{HooksAvailable: s.ring != nil}
	tc, err := s.scope(ctx, cid)
	if err != nil {
		return out, err
	}
	rows, err := s.db.Scoped().QueryContext(ctx, `SELECT id,name,scopes,expires_at FROM tenant_api_keys WHERE tenant_id=? AND community_id=? ORDER BY id`, tc.TenantID, cid)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var k Credential
		var raw []byte
		if err := rows.Scan(&k.ID, &k.Name, &raw, &k.Expires); err != nil {
			rows.Close()
			return out, err
		}
		if err := json.Unmarshal(raw, &k.Scopes); err != nil {
			rows.Close()
			return out, err
		}
		out.Keys = append(out.Keys, k)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, err
	}
	rows, err = s.db.Scoped().QueryContext(ctx, `SELECT id,name,topic,endpoint_label FROM outgoing_webhooks WHERE tenant_id=? AND community_id=? ORDER BY id`, tc.TenantID, cid)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var h Hook
		if err := rows.Scan(&h.ID, &h.Name, &h.Topic, &h.Endpoint); err != nil {
			rows.Close()
			return out, err
		}
		out.Hooks = append(out.Hooks, h)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, err
	}
	rows, err = s.db.Scoped().QueryContext(ctx, `SELECT id,hook_id,topic,state,attempts,response_code,updated_at FROM webhook_deliveries WHERE tenant_id=? AND community_id=? ORDER BY seq DESC LIMIT 50`, tc.TenantID, cid)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var d Delivery
		if err := rows.Scan(&d.ID, &d.HookID, &d.Topic, &d.State, &d.Attempts, &d.HTTP, &d.Updated); err != nil {
			return out, err
		}
		out.Deliveries = append(out.Deliveries, d)
	}
	return out, rows.Err()
}

func (s *Service) CreateKey(ctx context.Context, cid, name string, scopes []string, expires int64) (Credential, string, error) {
	tc, err := s.scope(ctx, cid)
	if err != nil {
		return Credential{}, "", err
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 || len(scopes) == 0 || len(scopes) > len(Scopes) || expires < 0 || expires != 0 && expires <= s.now().Unix() {
		return Credential{}, "", ErrInvalid
	}
	scopes = slices.Clone(scopes)
	slices.Sort(scopes)
	scopes = slices.Compact(scopes)
	for _, scope := range scopes {
		if !slices.Contains(Scopes, scope) {
			return Credential{}, "", ErrInvalid
		}
	}
	sk, err := randomSecret()
	if err != nil {
		return Credential{}, "", err
	}
	k := Credential{ID: database.NewUUIDv7Hex(), Name: name, Scopes: scopes, Expires: expires}
	token := "sak_" + k.ID + "_" + sk
	digest := sha256.Sum256([]byte(token))
	raw, _ := json.Marshal(scopes)
	err = s.insert(ctx, tc.TenantID, false, `INSERT INTO tenant_api_keys (id,tenant_id,community_id,actor_id,name,scopes,token_hash,expires_at,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		k.ID, tc.TenantID, cid, tc.ActorID, name, string(raw), digest[:], expires, s.now().Unix())
	if err != nil {
		return Credential{}, "", err
	}
	return k, token, nil
}

func (s *Service) CreateHook(ctx context.Context, cid, name, topic, endpoint string) (Hook, string, error) {
	tc, err := s.scope(ctx, cid)
	if err != nil {
		return Hook{}, "", err
	}
	if s.ring == nil {
		return Hook{}, "", ErrUnavailable
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 || !slices.Contains(Topics, topic) || len(endpoint) > 2048 {
		return Hook{}, "", ErrInvalid
	}
	clean, err := netpolicy.PublicURL(endpoint)
	if err != nil {
		return Hook{}, "", ErrInvalid
	}
	parsed, err := url.Parse(clean)
	if err != nil || parsed.Scheme != "https" {
		return Hook{}, "", ErrInvalid
	}
	h := Hook{ID: database.NewUUIDv7Hex(), Name: name, Topic: topic, Endpoint: parsed.Scheme + "://" + parsed.Host}
	sk, err := randomSecret()
	if err != nil {
		return Hook{}, "", err
	}
	seal := func(kind, value string) (string, error) {
		return s.ring.EncryptString(value, crypto.AADScope{TenantID: tc.TenantID, ResourceType: kind, ResourceID: h.ID})
	}
	u, err := seal("webhook_url", clean)
	if err != nil {
		return Hook{}, "", err
	}
	sig, err := seal("webhook_secret", sk)
	if err != nil {
		return Hook{}, "", err
	}
	err = s.insert(ctx, tc.TenantID, true, `INSERT INTO outgoing_webhooks(id,tenant_id,community_id,actor_id,name,topic,endpoint_label,sealed_url,sealed_secret,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		h.ID, tc.TenantID, cid, tc.ActorID, h.Name, h.Topic, h.Endpoint, u, sig, s.now().Unix())
	if err != nil {
		return Hook{}, "", err
	}
	return h, sk, nil
}
func (s *Service) Remove(ctx context.Context, cid, id string, isHook bool) error {
	tc, err := s.scope(ctx, cid)
	if err != nil {
		return err
	}
	q := `DELETE FROM tenant_api_keys WHERE tenant_id=? AND community_id=? AND id=?`
	if isHook {
		q = `DELETE FROM outgoing_webhooks WHERE tenant_id=? AND community_id=? AND id=?`
	}
	res, err := s.db.Scoped().ExecContext(ctx, q, tc.TenantID, cid, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrDenied
	}
	return nil
}

type KeyPrincipal struct {
	ID         string
	Context    tenant.Context
	Generation string `json:"-"`
}

func (s *Service) Authenticate(ctx context.Context, token, cid, required string) (KeyPrincipal, error) {
	var p KeyPrincipal
	if len(token) != 101 {
		return p, ErrDenied
	}
	parts := strings.Split(token, "_")
	if len(parts) != 3 || parts[0] != "sak" || !publicID.MatchString(parts[1]) || len(parts[2]) != 64 {
		return p, ErrDenied
	}
	var tid, community, actor string
	var expected, raw []byte
	var expires int64
	// The globally unique public ID routes authentication to its tenant before token verification.
	err := s.db.Raw().QueryRowContext(ctx, `SELECT tenant_id,community_id,actor_id,token_hash,scopes,expires_at FROM tenant_api_keys WHERE id=?`, parts[1]).Scan(&tid, &community, &actor, &expected, &raw, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrDenied
	}
	if err != nil {
		return p, err
	}
	hash := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(hash[:], expected) != 1 || community != cid || expires != 0 && expires <= s.now().Unix() {
		return p, ErrDenied
	}
	scopeCtx := tenant.WithContext(ctx, tenant.Context{TenantID: tid, CommunityID: cid, ActorID: actor})
	if err = s.manager(scopeCtx, tid, cid, actor); err != nil {
		return p, err
	}
	var scopes []string
	if err = json.Unmarshal(raw, &scopes); err != nil {
		return p, err
	}
	if !slices.Contains(scopes, required) {
		return p, ErrScope
	}
	if err := s.admit(scopeCtx, tid, parts[1]); err != nil {
		return p, err
	}
	return KeyPrincipal{
		ID: parts[1], Context: tenant.Context{TenantID: tid, CommunityID: cid, ActorID: actor},
		Generation: keyGeneration(expected),
	}, nil
}
func (s *Service) admit(ctx context.Context, tid, id string) error {
	return s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		minute := s.now().Unix() / 60
		for _, slot := range []struct {
			name  string
			limit int
		}{{"tenant", s.tenantRPM}, {id, s.keyRPM}} {
			q := `INSERT INTO api_rate_windows (tenant_id,bucket,minute,calls) VALUES(?,?,?,1)`
			if s.dialect == database.DialectMySQL {
				q += " ON DUPLICATE KEY UPDATE calls=calls+1"
			} else {
				q += " ON CONFLICT(tenant_id,bucket,minute) DO UPDATE SET calls=calls+1"
			}
			if _, err := tx.ExecContext(ctx, q, tid, slot.name, minute); err != nil {
				return err
			}
			row, err := tx.QueryRowContext(ctx, `SELECT calls FROM api_rate_windows WHERE tenant_id=? AND bucket=? AND minute=?`, tid, slot.name, minute)
			if err != nil {
				return err
			}
			var n int
			if err = row.Scan(&n); err != nil {
				return err
			}
			if n > slot.limit {
				return ErrLimited
			}
		}
		return nil
	})
}

func (s *Service) insert(ctx context.Context, tid string, hook bool, q string, args ...any) error {
	return s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		row, err := tx.QueryRowContext(ctx, `SELECT id AS tenant_id FROM tenants WHERE id=? AND status='active'`+s.lock(), tid)
		if err != nil {
			return err
		}
		var id string
		if err := row.Scan(&id); err != nil {
			return err
		}
		count, limit := `SELECT COUNT(*) FROM tenant_api_keys WHERE tenant_id=?`, 32
		if hook {
			count, limit = `SELECT COUNT(*) FROM outgoing_webhooks WHERE tenant_id=?`, 16
		}
		row, err = tx.QueryRowContext(ctx, count, tid)
		if err != nil {
			return err
		}
		var n int
		if err := row.Scan(&n); err != nil {
			return err
		}
		if n >= limit {
			return ErrCapacity
		}
		_, err = tx.ExecContext(ctx, q, args...)
		return err
	})
}

func (s *Service) Rotate(ctx context.Context, cid, id string, hook bool) (string, error) {
	tc, err := s.scope(ctx, cid)
	if err != nil {
		return "", err
	}
	if !publicID.MatchString(id) {
		return "", ErrInvalid
	}
	secret, err := randomSecret()
	if err != nil {
		return "", err
	}
	var res sql.Result
	if hook {
		if s.ring == nil {
			return "", ErrUnavailable
		}
		sealed, err := s.ring.EncryptString(secret, crypto.AADScope{TenantID: tc.TenantID, ResourceType: "webhook_secret", ResourceID: id})
		if err != nil {
			return "", err
		}
		res, err = s.db.Scoped().ExecContext(ctx, `UPDATE outgoing_webhooks SET sealed_secret=?,actor_id=? WHERE tenant_id=? AND community_id=? AND id=?`, sealed, tc.ActorID, tc.TenantID, cid, id)
		if err != nil {
			return "", err
		}
	} else {
		secret = "sak_" + id + "_" + secret
		digest := sha256.Sum256([]byte(secret))
		res, err = s.db.Scoped().ExecContext(ctx, `UPDATE tenant_api_keys SET token_hash=?,actor_id=? WHERE tenant_id=? AND community_id=? AND id=?`, digest[:], tc.ActorID, tc.TenantID, cid, id)
		if err != nil {
			return "", err
		}
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", ErrDenied
	}
	return secret, nil
}
