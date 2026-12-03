// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package userbotpool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

var (
	ErrIdentity  = errors.New("请先关联自己的 Telegram 账号，并使用租户管理员会话")
	ErrNotFound  = errors.New("账号或授权资源不存在")
	ErrInput     = errors.New("授权或回填请求无效")
	ErrConflict  = errors.New("账号或任务状态已变更")
	ErrLease     = errors.New("UserBot worker lease expired")
	ErrProtected = errors.New("channel history access denied")
	ErrReauth    = errors.New("Telegram session no longer authorized")
	ErrMismatch  = errors.New("Telegram identity does not match the consenting user")
)

const (
	LoginTTL = 5 * time.Minute
	leaseTTL = 45 * time.Second
	PageSize = 40
)
const ownerEligible = tenantstore.AuthorizedUserBotOwnerSQL
const tenantActive = `EXISTS(SELECT 1 FROM tenants t WHERE t.id=a.tenant_id AND t.status='active')`

type Store struct {
	db           *database.PlatformDB
	dialect      database.Dialect
	keys         *crypto.KeyRing
	bill         *billing.Service
	archive      *knowledgearchive.Store
	distribution *distribution.Store
	senderBotID  int64
	media        *mediaassets.Store
}

func Open(cfg *config.Config, db *database.PlatformDB, dialect database.Dialect) (*Store, error) {
	if cfg == nil || cfg.Env == nil || !cfg.IsSaaSMode() || !cfg.HostedUserBotsEnabled() {
		return nil, nil
	}
	kr, err := crypto.ParseKEKFromEnv(cfg.Env.Get(config.KeyMasterKEK))
	if err != nil {
		return nil, errors.New("hosted UserBots need SAKURA_MASTER_KEK")
	}
	pool := &Store{db: db, dialect: dialect, keys: kr, bill: billing.NewService(db, dialect), archive: knowledgearchive.NewStore(db.Scoped(), dialect).WithPauseHook(CancelOnPause)}
	if id, ok := tg.BotIDFromToken(cfg.TelegramBotToken()); ok {
		pool.distribution = distribution.New(db, dialect, nil)
		pool.senderBotID = id
		pool.media, err = mediaassets.Open(cfg, db, dialect)
		if err != nil {
			return nil, err
		}
	}
	return pool, nil
}
func (s *Store) lock() string {
	if s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}
func (s *Store) now(ctx context.Context) (int64, error) {
	if s.dialect != database.DialectMySQL {
		return time.Now().UnixMilli(), nil
	}
	var ms int64
	err := s.db.Raw().QueryRowContext(ctx, `SELECT CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)`).Scan(&ms)
	return ms, err
}

type Account struct {
	TelegramID string `json:"telegram_id,omitempty"`
	ID         string `json:"id"`
	State      string `json:"state"`
	Owned      bool   `json:"owned"`
	Generation int64  `json:"generation"`
	Deadline   int64  `json:"deadline_ms"`
	LastError  string `json:"last_error,omitempty"`
	NextMS     int64  `json:"next_ms,omitempty"`
}
type lease struct {
	id, tid, owner, kind, key  string
	tgID, generation, deadline int64
}

func (l lease) ctx(ctx context.Context) context.Context {
	return tenant.WithContext(ctx, tenant.Context{TenantID: l.tid, ActorID: l.owner})
}
func (s *Store) seal(l lease, kind string, plain []byte) (string, error) {
	e, err := s.keys.Encrypt(plain, crypto.AADScope{TenantID: l.tid, ResourceType: "userbot-" + kind, ResourceID: l.id + "/" + strconv.FormatInt(l.generation, 10)})
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(e)
	return string(b), err
}
func (s *Store) openBox(l lease, kind string, box string) ([]byte, error) {
	var e crypto.Envelope
	if json.Unmarshal([]byte(box), &e) != nil {
		return nil, ErrReauth
	}
	return s.keys.Decrypt(&e, crypto.AADScope{TenantID: l.tid, ResourceType: "userbot-" + kind, ResourceID: l.id + "/" + strconv.FormatInt(l.generation, 10)})
}
func (s *Store) List(ctx context.Context) ([]Account, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.Raw().ExecContext(ctx, `UPDATE tenant_userbots SET last_error=CASE WHEN state='revoking' THEN 'check_devices' ELSE 'authorization_expired' END,state='disabled',session_box=NULL,prompt_box=NULL,proof_box=NULL,prompt_nonce='',prompt_kind='',prompt_until=0,fence='',lease_until=0
		WHERE tenant_id=? AND state IN ('authorizing','revoking') AND deadline_ms<=`+s.clockSQL(), tc.TenantID); err != nil {
		return nil, err
	}
	rows, err := s.db.Raw().QueryContext(ctx, `SELECT id,state,owner_id=?,generation,deadline_ms,last_error,next_ms,CASE WHEN owner_id=? THEN CAST(telegram_user_id AS CHAR) ELSE '' END FROM tenant_userbots WHERE tenant_id=? ORDER BY consented_ms DESC,id`, tc.ActorID, tc.ActorID, tc.TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Account{}
	for rows.Next() {
		var a Account
		if err := rows.Scan(&a.ID, &a.State, &a.Owned, &a.Generation, &a.Deadline, &a.LastError, &a.NextMS, &a.TelegramID); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) Enroll(ctx context.Context, consent bool) (string, error) {
	if !consent {
		return "", ErrInput
	}
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return "", err
	}
	now, err := s.now(ctx)
	if err != nil {
		return "", err
	}
	tx, err := s.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT m.tenant_id FROM tenant_members m JOIN tenants t ON t.id=m.tenant_id WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND m.role IN ('tenant_owner','tenant_admin') AND t.status='active'`+s.lock(), tc.TenantID, tc.ActorID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrIdentity
	}
	if err != nil {
		return "", err
	}
	var subject string
	err = tx.QueryRowContext(ctx, `SELECT i.subject FROM user_identities i JOIN platform_users u ON u.id=i.user_id WHERE i.user_id=? AND i.provider='telegram_oidc' AND u.status='active'`, tc.ActorID).Scan(&subject)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrIdentity
	}
	if err != nil {
		return "", err
	}
	tgID, e := strconv.ParseInt(subject, 10, 64)
	if e != nil || tgID <= 0 {
		return "", ErrIdentity
	}
	var oldState, oldOwner string
	var cooldown int64
	err = tx.QueryRowContext(ctx, `SELECT id,state,owner_id,next_ms FROM tenant_userbots WHERE tenant_id=? AND telegram_user_id=?`+s.lock(), tc.TenantID, tgID).Scan(&id, &oldState, &oldOwner, &cooldown)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if oldState != "" && (oldOwner != tc.ActorID || oldState == "ready" || oldState == "revoking") {
		return "", ErrConflict
	}
	if cooldown > now && oldState == "disabled" {
		return "", ErrConflict
	}
	if oldState == "authorizing" {
		return id, nil
	}
	if err = s.bill.AdmitTeamResource(ctx, tx, "userbots"); err != nil {
		return "", err
	}
	deadline := now + LoginTTL.Milliseconds()
	if oldState == "" {
		id = database.NewUUIDv7Hex()
		_, err = tx.ExecContext(ctx, `INSERT INTO tenant_userbots (id,tenant_id,owner_id,telegram_user_id,state,generation,consented_ms,deadline_ms) VALUES(?,?,?,?,'authorizing',1,?,?)`, id, tc.TenantID, tc.ActorID, tgID, now, deadline)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE tenant_userbots SET state='authorizing',generation=generation+1,consented_ms=?,deadline_ms=?,session_box=NULL,prompt_box=NULL,proof_box=NULL,prompt_nonce='',prompt_kind='',prompt_until=0,fence='',lease_until=0,next_ms=0,last_error='' WHERE id=? AND tenant_id=? AND owner_id=?`, now, deadline, id, tc.TenantID, tc.ActorID)
	}
	if err != nil {
		return "", err
	}
	if oldState != "" {
		if err = forgetUserBotPeers(ctx, tx, tc.TenantID, id); err != nil {
			return "", err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE userbot_history_jobs SET state='cancelled',invite_box=NULL WHERE tenant_id=? AND account_id=? AND state='queued'`, tc.TenantID, id); err != nil {
			return "", err
		}
	}
	return id, tx.Commit()
}

type SRPParameters struct {
	Salt1 []byte `json:"salt1"`
	Salt2 []byte `json:"salt2"`
	G     int    `json:"g"`
	P     []byte `json:"p"`
	B     []byte `json:"b"`
}
type Prompt struct {
	Kind  string         `json:"kind"`
	Nonce string         `json:"nonce,omitempty"`
	Until int64          `json:"until_ms"`
	QR    []byte         `json:"qr_png,omitempty"`
	SRP   *SRPParameters `json:"srp,omitempty"`
}
type Proof struct {
	Nonce string `json:"nonce"`
	A     []byte `json:"a"`
	M1    []byte `json:"m1"`
}

func (s *Store) Prompt(ctx context.Context, id string) (Prompt, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return Prompt{}, err
	}
	now, err := s.now(ctx)
	if err != nil {
		return Prompt{}, err
	}
	l := lease{tid: tc.TenantID, id: id}
	var box sql.NullString
	err = s.db.Raw().QueryRowContext(ctx, `SELECT a.generation,a.fence,a.prompt_box FROM tenant_userbots a WHERE a.id=? AND a.tenant_id=? AND a.owner_id=? AND a.state='authorizing' AND a.deadline_ms>? AND a.lease_until>? AND a.prompt_until>? AND `+tenantActive+" AND "+ownerEligible, id, tc.TenantID, tc.ActorID, now, now, now).Scan(&l.generation, &l.key, &box)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !box.Valid {
		return Prompt{Kind: "waiting"}, nil
	}
	if err != nil {
		return Prompt{}, err
	}
	plain, err := s.openBox(l, "prompt-"+l.key, box.String)
	if err != nil {
		return Prompt{}, err
	}
	var p Prompt
	err = json.Unmarshal(plain, &p)
	return p, err
}
func (s *Store) SubmitProof(ctx context.Context, id string, p Proof) error {
	return s.submitProof(ctx, id, p, "")
}

// SubmitProofForSession binds a browser's proof to its current database session.
func (s *Store) SubmitProofForSession(ctx context.Context, id string, p Proof, sessionID string) error {
	if sessionID == "" {
		return ErrIdentity
	}
	return s.submitProof(ctx, id, p, sessionID)
}

func (s *Store) submitProof(ctx context.Context, id string, p Proof, sessionID string) error {
	if len(p.A) != 256 || len(p.M1) != 32 || len(p.Nonce) != 32 {
		return ErrInput
	}
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	tx, err := s.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	l := lease{tid: tc.TenantID, id: id}
	clock := s.clockSQL()
	promptLive := `lease_until>` + clock + ` AND deadline_ms>` + clock + ` AND prompt_until>` + clock
	err = tx.QueryRowContext(ctx, `SELECT a.generation,a.fence FROM tenant_userbots a WHERE a.tenant_id=? AND a.id=? AND a.owner_id=?
		AND a.state='authorizing' AND a.prompt_kind='srp' AND a.prompt_nonce=? AND a.proof_box IS NULL AND `+promptLive+` AND `+tenantActive+" AND "+ownerEligible+s.lock(),
		tc.TenantID, id, tc.ActorID, p.Nonce).Scan(&l.generation, &l.key)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	b, _ := json.Marshal(p)
	sealed, err := s.seal(l, "proof-"+l.key, b)
	if err != nil {
		return err
	}
	if sessionID != "" {
		// Acquire the session lock after the account lock and keep it until
		// commit, so a concurrent revocation cannot pass a stale session check.
		var accessUntil string
		err = tx.QueryRowContext(ctx, `SELECT CAST(access_until AS CHAR) FROM auth_sessions
			WHERE tenant_id=? AND user_id=? AND id=? AND revoked_at IS NULL`+s.lock(), tc.TenantID, tc.ActorID, sessionID).Scan(&accessUntil)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIdentity
		}
		if err != nil {
			return err
		}
		until, err := time.Parse(time.DateTime, accessUntil)
		if err != nil || !until.After(time.Now().UTC()) {
			return ErrIdentity
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE tenant_userbots AS a SET proof_box=? WHERE a.tenant_id=? AND a.id=?
		AND a.fence=? AND a.prompt_nonce=? AND a.proof_box IS NULL AND `+promptLive+` AND `+tenantActive+" AND "+ownerEligible,
		sealed, tc.TenantID, id, l.key, p.Nonce)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return tx.Commit()
}

func (s *Store) Disable(ctx context.Context, id string) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	now, err := s.now(ctx)
	if err != nil {
		return err
	}
	tx, err := s.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var role string
	err = tx.QueryRowContext(ctx, `SELECT m.role FROM tenant_members m JOIN tenants t ON t.id=m.tenant_id WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND t.status='active'`+s.lock(), tc.TenantID, tc.ActorID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) || err == nil && role != tenant.RoleTenantOwner && role != tenant.RoleTenantAdmin {
		return ErrIdentity
	}
	if err != nil {
		return err
	}
	var state, owner string
	var hasSession bool
	err = tx.QueryRowContext(ctx, `SELECT state,owner_id,session_box IS NOT NULL FROM tenant_userbots WHERE tenant_id=? AND id=?`+s.lock(), tc.TenantID, id).Scan(&state, &owner, &hasSession)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if owner != tc.ActorID && role != tenant.RoleTenantOwner {
		return ErrIdentity
	}
	if state == "disabled" || state == "revoking" {
		return nil
	}
	next := "disabled"
	if hasSession {
		next = "revoking"
	}
	_, err = tx.ExecContext(ctx, `UPDATE tenant_userbots SET state=?,fence='',lease_until=0,deadline_ms=?,next_ms=0,prompt_box=NULL,proof_box=NULL,prompt_kind='',prompt_nonce='',prompt_until=0,last_error='' WHERE tenant_id=? AND id=?`, next, now+LoginTTL.Milliseconds(), tc.TenantID, id)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE userbot_history_jobs SET state='cancelled',invite_box=NULL WHERE tenant_id=? AND account_id=? AND state='queued'`, tc.TenantID, id); err != nil {
		return err
	}
	if err = forgetUserBotPeers(ctx, tx, tc.TenantID, id); err != nil {
		return err
	}
	return tx.Commit()
}

func forgetUserBotPeers(ctx context.Context, tx *sql.Tx, tenantID, account string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM userbot_peer_cache WHERE tenant_id=? AND account_id=?`, tenantID, account); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM userbot_external_peer_cache WHERE tenant_id=? AND account_id=?`, tenantID, account)
	return err
}
