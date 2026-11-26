// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package breakglass

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	ErrDenied      = errors.New("break-glass access denied")
	ErrInvalid     = errors.New("invalid break-glass request")
	ErrUnavailable = errors.New("ticket or authorized resource unavailable")
	ErrExpired     = errors.New("break-glass ticket expired")
	ErrState       = errors.New("break-glass authorization changed")
	ErrAudit       = errors.New("break-glass audit integrity failure")
	opaqueID       = regexp.MustCompile("^[0-9a-f]{32}$")
)

const (
	Diagnostic = "chat_diagnostics"
	Message    = "archive_message"
)

type Store struct {
	db      *sql.DB
	dialect database.Dialect
	now     func() time.Time
}

func New(db *database.PlatformDB, d database.Dialect, clock func() time.Time) *Store {
	if clock == nil {
		clock = time.Now
	}
	return &Store{db: db.Raw(), dialect: d, now: clock}
}
func (s *Store) lock() string {
	if s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}

type Actor struct {
	User, Tenant, SessionHash string
	OwnerVerified             bool
}

func SessionActor(uid, tid, raw string, owner bool) Actor {
	sum := sha256.Sum256([]byte(raw))
	return Actor{uid, tid, hex.EncodeToString(sum[:]), owner}
}

type login struct {
	role, name string
	owner      bool
}
type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Store) login(ctx context.Context, q queryer, a Actor, lock bool) (login, error) {
	var l login
	if !opaqueID.MatchString(a.User) || !opaqueID.MatchString(a.Tenant) || len(a.SessionHash) != 64 {
		return l, ErrDenied
	}
	sqlText := `SELECT m.role,u.username,u.is_platform_owner FROM auth_sessions s
 JOIN platform_users u ON u.id=s.user_id AND u.status='active' JOIN tenant_members m ON m.user_id=s.user_id AND m.tenant_id=s.tenant_id AND m.status='active'
 JOIN tenants t ON t.id=s.tenant_id AND t.status='active' WHERE s.user_id=? AND s.tenant_id=? AND s.access_hash=? AND s.revoked_at IS NULL AND s.access_until>?`
	if lock {
		sqlText += s.lock()
	}
	err := q.QueryRowContext(ctx, sqlText, a.User, a.Tenant, a.SessionHash, s.now().UTC().Format("2006-01-02 15:04:05.000000")).Scan(&l.role, &l.name, &l.owner)
	if errors.Is(err, sql.ErrNoRows) {
		return l, ErrDenied
	}
	l.owner = l.owner && a.OwnerVerified
	return l, err
}
func (s *Store) operatorEpoch(ctx context.Context, q queryer, uid string, allowOwner, lock bool) (string, error) {
	suffix := ""
	if lock {
		suffix = s.lock()
	}
	var own bool
	var at string
	err := q.QueryRowContext(ctx, "SELECT is_platform_owner,CAST(updated_at AS CHAR) FROM platform_users WHERE id=? AND status='active'"+suffix, uid).Scan(&own, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrDenied
	}
	if err != nil {
		return "", err
	}
	if own && allowOwner {
		return "owner:" + at, nil
	}
	var epoch string
	err = q.QueryRowContext(ctx, "SELECT epoch FROM break_glass_operators WHERE user_id=? AND active=TRUE"+suffix, uid).Scan(&epoch)
	if err == nil {
		return "seat:" + epoch, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	// Existing platform_ops assignments are trusted only in the deployment's
	// reserved platform tenant. A business tenant cannot appoint platform staff.
	err = q.QueryRowContext(ctx, `SELECT CAST(updated_at AS CHAR) FROM tenant_members WHERE tenant_id=? AND user_id=? AND role='platform_ops' AND status='active'`+suffix, tenant.DefaultTenantID, uid).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrDenied
	}
	if err != nil {
		return "", err
	}
	return "ops:" + at, nil
}
func (s *Store) Operator(ctx context.Context, a Actor) (bool, error) {
	_, err := s.login(ctx, s.db, a, false)
	if err != nil {
		return false, err
	}
	_, err = s.operatorEpoch(ctx, s.db, a.User, a.OwnerVerified, false)
	if errors.Is(err, ErrDenied) {
		return false, nil
	}
	return err == nil, err
}

type Scope struct {
	Tenant    string `json:"tenant_id"`
	Community string `json:"community_id"`
	Asset     string `json:"asset_id"`
	Kind      string `json:"resource_kind"`
	MessageID int64  `json:"message_id,omitempty"`
}
type Request struct {
	Scope
	Reason  string `json:"reason"`
	Minutes int    `json:"minutes"`
}
type Ticket struct {
	Scope
	ScopeFingerprint                                string `json:"scope_fingerprint,omitempty"`
	ID                                              string `json:"id"`
	Operator                                        string `json:"operator_id"`
	OperatorName                                    string `json:"operator_name"`
	Reason                                          string `json:"reason"`
	Created                                         int64  `json:"created_at"`
	Expires                                         int64  `json:"expires_at"`
	State                                           string `json:"state"`
	ApprovedBy                                      string `json:"approved_by,omitempty"`
	ApprovedRevision                                int64  `json:"approved_revision,omitempty"`
	Decided                                         int64  `json:"decided_at,omitempty"`
	epoch, ownerEpoch, chain, salt, scopeHash, head string
	count                                           int64
}

const ticketSelect = `SELECT r.id,r.tenant_id,r.community_id,r.asset_id,r.resource_kind,r.message_id,r.operator_id,u.username,r.operator_epoch,r.reason,r.created_at,r.expires_at,r.chain_id,r.audit_salt,r.scope_hash,
 d.state,d.approved_by,d.owner_epoch,d.resource_revision,d.decided_at,d.event_count,d.head_hash
 FROM break_glass_tickets r JOIN break_glass_decisions d ON d.ticket_id=r.id AND d.tenant_id=r.tenant_id JOIN platform_users u ON u.id=r.operator_id `

type scanner interface{ Scan(...any) error }

func scanTicket(row scanner) (Ticket, error) {
	var t Ticket
	err := row.Scan(&t.ID, &t.Tenant, &t.Community, &t.Asset, &t.Kind, &t.MessageID, &t.Operator, &t.OperatorName, &t.epoch, &t.Reason, &t.Created, &t.Expires, &t.chain, &t.salt, &t.scopeHash,
		&t.State, &t.ApprovedBy, &t.ownerEpoch, &t.ApprovedRevision, &t.Decided, &t.count, &t.head)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrUnavailable
	}
	t.ScopeFingerprint = t.scopeHash
	return t, err
}
func digest(key string, fields ...any) string {
	raw, _ := json.Marshal(fields)
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil))
}
func (t Ticket) fingerprint() string {
	return digest(t.salt, "request-v1", t.ID, t.Scope, t.Operator, t.epoch, t.Reason, t.Created, t.Expires)
}
func (s *Store) ticket(ctx context.Context, tx *sql.Tx, id string) (Ticket, error) {
	if !opaqueID.MatchString(id) {
		return Ticket{}, ErrUnavailable
	}
	t, err := scanTicket(tx.QueryRowContext(ctx, ticketSelect+"WHERE r.id=?"+s.lock(), id))
	if err == nil && t.fingerprint() != t.scopeHash {
		return t, ErrAudit
	}
	return t, err
}
func (s *Store) Create(ctx context.Context, a Actor, in Request) (Ticket, error) {
	in.Reason = strings.TrimSpace(in.Reason)
	if !opaqueID.MatchString(in.Tenant) || !opaqueID.MatchString(in.Community) || !opaqueID.MatchString(in.Asset) || in.Kind != Diagnostic && in.Kind != Message ||
		in.Kind == Message && in.MessageID <= 0 || in.Kind == Diagnostic && in.MessageID != 0 || in.Minutes < 1 || in.Minutes > 60 ||
		utf8.RuneCountInString(in.Reason) < 6 || utf8.RuneCountInString(in.Reason) > 512 || strings.IndexFunc(in.Reason, func(r rune) bool {
			return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
		}) >= 0 {
		return Ticket{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Ticket{}, err
	}
	defer tx.Rollback()
	l, err := s.login(ctx, tx, a, true)
	if err != nil {
		return Ticket{}, err
	}
	epoch, err := s.operatorEpoch(ctx, tx, a.User, a.OwnerVerified, true)
	if err != nil {
		return Ticket{}, err
	}
	var tid string
	err = tx.QueryRowContext(ctx, "SELECT id FROM tenants WHERE id=? AND status='active'"+s.lock(), in.Tenant).Scan(&tid)
	if errors.Is(err, sql.ErrNoRows) {
		return Ticket{}, ErrUnavailable
	}
	if err != nil {
		return Ticket{}, err
	}
	// Do not probe private resources on behalf of a requester without a grant.
	var seed [32]byte
	if _, err = rand.Read(seed[:]); err != nil {
		return Ticket{}, err
	}
	now := s.now()
	t := Ticket{Scope: in.Scope, ID: database.NewUUIDv7Hex(), Operator: a.User, OperatorName: l.name, Reason: in.Reason, Created: now.UnixMilli(), Expires: now.Add(time.Duration(in.Minutes) * time.Minute).UnixMilli(), State: "pending", epoch: epoch, chain: database.NewUUIDv7Hex(), salt: hex.EncodeToString(seed[:])}
	t.scopeHash = t.fingerprint()
	t.ScopeFingerprint = t.scopeHash
	_, err = tx.ExecContext(ctx, `INSERT INTO break_glass_tickets(id,tenant_id,community_id,asset_id,resource_kind,message_id,operator_id,operator_epoch,reason,created_at,expires_at,chain_id,audit_salt,scope_hash)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, t.ID, t.Tenant, t.Community, t.Asset, t.Kind, t.MessageID, t.Operator, t.epoch, t.Reason, t.Created, t.Expires, t.chain, t.salt, t.scopeHash)
	if err != nil {
		return Ticket{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO break_glass_decisions(ticket_id,tenant_id,state) VALUES(?,?,'pending')`, t.ID, t.Tenant)
	if err != nil {
		return Ticket{}, err
	}
	if err = s.append(ctx, tx, &t, a.User, "requested", "pending"); err != nil {
		return Ticket{}, err
	}
	return t, tx.Commit()
}
func (s *Store) Tickets(ctx context.Context, a Actor, owner bool) ([]Ticket, error) {
	l, err := s.login(ctx, s.db, a, false)
	if err != nil {
		return nil, err
	}
	where := "WHERE r.operator_id=?"
	key := a.User
	if owner {
		if l.role != tenant.RoleTenantOwner {
			return nil, ErrDenied
		}
		where = "WHERE r.tenant_id=?"
		key = a.Tenant
	} else if _, err = s.operatorEpoch(ctx, s.db, a.User, a.OwnerVerified, false); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, ticketSelect+where+" ORDER BY r.created_at DESC,r.id DESC LIMIT 100", key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Ticket{}
	for rows.Next() {
		t, err := scanTicket(rows)
		if err != nil {
			return nil, err
		}
		if (t.State == "approved" || t.State == "pending") && t.Expires <= s.now().UnixMilli() {
			t.State = "expired"
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
