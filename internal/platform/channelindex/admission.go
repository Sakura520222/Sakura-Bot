// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
// Package channelindex owns explicit channel collection and publication consent.
package channelindex

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	ErrInvalid     = errors.New("invalid channel index request")
	ErrMissing     = errors.New("channel asset unavailable")
	ErrForbidden   = errors.New("channel index administration denied")
	ErrInactive    = errors.New("channel index consent inactive")
	ErrConflict    = errors.New("channel index authorization changed")
	ErrTelegram    = errors.New("Telegram source authorization denied")
	ErrUnavailable = errors.New("live Telegram verification unavailable")
	publicName     = regexp.MustCompile("^[a-z][a-z0-9_]{0,31}$")
)

type Enrollment struct {
	TenantID          string `json:"-"`
	CommunityID       string `json:"community_id"`
	ManagedChatID     string `json:"managed_chat_id"`
	TelegramChatID    int64  `json:"telegram_chat_id,string"`
	MainBotID         int64  `json:"main_bot_id,string,omitempty"`
	CreatorUserID     string `json:"-"`
	CreatorTelegramID int64  `json:"-"`
	Enabled           bool   `json:"enabled"`
	Revision          int64  `json:"revision"`
	StartedAt         int64  `json:"started_at"`
	VerifiedAt        int64  `json:"verified_at"`
	PublicConsent     bool   `json:"public_consent"`
	PublicUsername    string `json:"public_username,omitempty"`
	PublicSince       int64  `json:"public_since"`
	UpdatedAt         int64  `json:"updated_at"`
}

// MainProof is constructed server-side from a current successful interrogation
// of the exact channel, the main Bot's own administrator identity and its creator.
type MainProof struct {
	ChatID, MainBotID, CreatorTelegramID int64
	PublicUsername                       string
}
type Verifier func(context.Context, int64, int64) (MainProof, error)

type Store struct {
	db      *sql.DB
	dialect database.Dialect
	now     func() time.Time
}

func New(db *database.PlatformDB, dialect database.Dialect) *Store {
	return &Store{db: db.Raw(), dialect: dialect, now: time.Now}
}

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Store) lock(write bool) string {
	if write && s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}

const fields = `e.tenant_id,e.community_id,e.managed_chat_id,e.telegram_chat_id,e.main_bot_id,e.creator_user_id,e.creator_telegram_id,e.enabled,e.revision,e.started_at,e.verified_at,e.public_consent,e.public_username,e.public_since,e.updated_at`

func (v *Enrollment) dest() []any {
	return []any{&v.TenantID, &v.CommunityID, &v.ManagedChatID, &v.TelegramChatID, &v.MainBotID, &v.CreatorUserID, &v.CreatorTelegramID, &v.Enabled, &v.Revision, &v.StartedAt, &v.VerifiedAt, &v.PublicConsent, &v.PublicUsername, &v.PublicSince, &v.UpdatedAt}
}

type manager struct {
	tid, cid, id, uid string
	peer, tg          int64
	enabled           bool
}

// Re-evaluate the account, its specific community role, OIDC link and the
// immutable managed asset. Posted Telegram IDs and cached session roles do
// not participate in the decision.
func (s *Store) manager(ctx context.Context, q querier, cid, id string, lock bool) (manager, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil || tc.ActorID == "" {
		return manager{}, ErrForbidden
	}
	m := manager{tid: tc.TenantID, cid: cid, id: id, uid: tc.ActorID}
	var role, grant string
	err = q.QueryRowContext(ctx, `SELECT tm.role,COALESCE(cg.role,''),mc.telegram_chat_id,mc.enabled
 FROM managed_chats mc JOIN communities c ON c.id=mc.community_id AND c.tenant_id=mc.tenant_id
 JOIN tenants t ON t.id=c.tenant_id AND t.status='active'
 JOIN tenant_members tm ON tm.tenant_id=t.id AND tm.user_id=? AND tm.status='active'
 JOIN platform_users u ON u.id=tm.user_id AND u.status='active'
 LEFT JOIN team_community_grants cg ON cg.tenant_id=tm.tenant_id AND cg.community_id=c.id AND cg.user_id=tm.user_id
 WHERE mc.tenant_id=? AND mc.community_id=? AND mc.id=? AND mc.chat_type='channel'`+s.lock(lock), tc.ActorID, tc.TenantID, cid, id).Scan(&role, &grant, &m.peer, &m.enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrMissing
	}
	if err != nil {
		return m, err
	}
	if role != tenant.RoleTenantOwner && role != tenant.RoleTenantAdmin && !(role == tenant.RoleCommunityMember && grant == tenant.RoleCommunityAdmin) {
		return m, ErrForbidden
	}
	var subject string
	err = q.QueryRowContext(ctx, `SELECT i.subject FROM user_identities i JOIN tenant_members tm ON tm.user_id=i.user_id WHERE tm.tenant_id=? AND tm.user_id=? AND i.provider='telegram_oidc' AND NOT EXISTS(SELECT 1 FROM user_identities other WHERE other.user_id=i.user_id AND other.provider=i.provider AND other.id<>i.id)`+s.lock(lock), m.tid, m.uid).Scan(&subject)
	if errors.Is(err, sql.ErrNoRows) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	m.tg, _ = strconv.ParseInt(subject, 10, 64)
	if m.tg <= 0 || strconv.FormatInt(m.tg, 10) != subject {
		m.tg = 0
	}
	return m, nil
}
func (s *Store) state(ctx context.Context, q querier, m manager, lock bool) (Enrollment, error) {
	var v Enrollment
	err := q.QueryRowContext(ctx, "SELECT "+fields+" FROM channel_index_enrollments e WHERE e.tenant_id=? AND e.community_id=? AND e.managed_chat_id=?"+s.lock(lock), m.tid, m.cid, m.id).Scan(v.dest()...)
	if errors.Is(err, sql.ErrNoRows) {
		return Enrollment{TenantID: m.tid, CommunityID: m.cid, ManagedChatID: m.id, TelegramChatID: m.peer}, nil
	}
	return v, err
}
func (s *Store) Get(ctx context.Context, cid, id string) (Enrollment, error) {
	m, e := s.manager(ctx, s.db, cid, id, false)
	if e != nil {
		return Enrollment{}, e
	}
	return s.state(ctx, s.db, m, false)
}

func checkProof(ctx context.Context, verify Verifier, peer, bot, creator int64) (MainProof, error) {
	if verify == nil || bot <= 0 {
		return MainProof{}, ErrUnavailable
	}
	if creator <= 0 {
		return MainProof{}, ErrForbidden
	}
	p, e := verify(ctx, peer, creator)
	if e != nil {
		return MainProof{}, e
	}
	if p.ChatID != peer || p.MainBotID != bot || p.CreatorTelegramID != creator {
		return MainProof{}, ErrTelegram
	}
	p.PublicUsername = strings.ToLower(p.PublicUsername)
	if !publicName.MatchString(p.PublicUsername) {
		p.PublicUsername = ""
	}
	return p, nil
}

func (s *Store) Enable(ctx context.Context, cid, id string, revision, bot int64, verify Verifier) (Enrollment, error) {
	return s.change(ctx, cid, id, revision, bot, "enable", verify)
}
func (s *Store) Disable(ctx context.Context, cid, id string, revision int64) (Enrollment, error) {
	return s.change(ctx, cid, id, revision, 0, "disable", nil)
}
func (s *Store) SetPublic(ctx context.Context, cid, id string, revision, bot int64, enabled bool, verify Verifier) (Enrollment, error) {
	if enabled {
		return s.change(ctx, cid, id, revision, bot, "public_grant", verify)
	}
	return s.change(ctx, cid, id, revision, 0, "public_revoke", nil)
}

func (s *Store) change(ctx context.Context, cid, id string, revision, bot int64, action string, verify Verifier) (Enrollment, error) {
	if revision < 0 {
		return Enrollment{}, ErrInvalid
	}
	positive := action == "enable" || action == "public_grant"
	var proof MainProof
	if positive {
		m, e := s.manager(ctx, s.db, cid, id, false)
		if e != nil {
			return Enrollment{}, e
		}
		if !m.enabled {
			return Enrollment{}, ErrInactive
		}
		proof, e = checkProof(ctx, verify, m.peer, bot, m.tg)
		if e != nil {
			return Enrollment{}, e
		}
		if action == "public_grant" && proof.PublicUsername == "" {
			return Enrollment{}, ErrTelegram
		}
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return Enrollment{}, e
	}
	defer tx.Rollback()
	m, e := s.manager(ctx, tx, cid, id, true)
	if e != nil {
		return Enrollment{}, e
	}
	if positive && (!m.enabled || m.peer != proof.ChatID || m.tg != proof.CreatorTelegramID) {
		return Enrollment{}, ErrConflict
	}
	v, e := s.state(ctx, tx, m, true)
	if e != nil {
		return Enrollment{}, e
	}
	if v.Revision != revision || v.TelegramChatID != m.peer {
		return Enrollment{}, ErrConflict
	}
	previousBot := v.MainBotID
	now := s.now().UnixMilli()
	if v.Revision > 0 && now <= v.UpdatedAt {
		now = v.UpdatedAt + 1
	}
	switch action {
	case "enable":
		if v.Enabled && v.MainBotID == bot && v.CreatorUserID == m.uid && v.CreatorTelegramID == m.tg {
			return v, nil
		}
		v.Enabled, v.MainBotID, v.CreatorUserID, v.CreatorTelegramID, v.StartedAt, v.VerifiedAt = true, bot, m.uid, m.tg, now, now
		v.PublicConsent, v.PublicUsername, v.PublicSince = false, "", 0
	case "disable":
		if !v.Enabled {
			return v, nil
		}
		v.Enabled = false
		v.PublicConsent, v.PublicUsername, v.PublicSince = false, "", 0
	case "public_grant":
		if !v.Enabled {
			return Enrollment{}, ErrInactive
		}
		if v.MainBotID != bot || v.CreatorUserID != m.uid || v.CreatorTelegramID != m.tg {
			return Enrollment{}, ErrConflict
		}
		if v.PublicConsent && v.PublicUsername == proof.PublicUsername {
			return v, nil
		}
		v.PublicConsent, v.PublicUsername, v.PublicSince, v.VerifiedAt = true, proof.PublicUsername, now, now
	case "public_revoke":
		if !v.PublicConsent {
			return v, nil
		}
		v.PublicConsent, v.PublicUsername, v.PublicSince = false, "", 0
	}
	v.Revision++
	v.UpdatedAt = now
	if revision == 0 {
		_, e = tx.ExecContext(ctx, `INSERT INTO channel_index_enrollments(tenant_id,community_id,managed_chat_id,telegram_chat_id,main_bot_id,creator_user_id,creator_telegram_id,enabled,revision,started_at,verified_at,public_consent,public_username,public_since,updated_by,updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, m.tid, cid, id, v.TelegramChatID, v.MainBotID, v.CreatorUserID, v.CreatorTelegramID, v.Enabled, v.Revision, v.StartedAt, v.VerifiedAt, v.PublicConsent, v.PublicUsername, v.PublicSince, m.uid, now)
	} else {
		var res sql.Result
		res, e = tx.ExecContext(ctx, `UPDATE channel_index_enrollments SET main_bot_id=?,creator_user_id=?,creator_telegram_id=?,enabled=?,revision=?,started_at=?,verified_at=?,public_consent=?,public_username=?,public_since=?,updated_by=?,updated_at=?
 WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_chat_id=? AND revision=?`, v.MainBotID, v.CreatorUserID, v.CreatorTelegramID, v.Enabled, v.Revision, v.StartedAt, v.VerifiedAt, v.PublicConsent, v.PublicUsername, v.PublicSince, m.uid, now, m.tid, cid, id, m.peer, revision)
		if e == nil {
			var n int64
			n, e = res.RowsAffected()
			if e == nil && n != 1 {
				return Enrollment{}, ErrConflict
			}
		}
	}
	if e != nil {
		return Enrollment{}, e
	}
	if action == "enable" && revision > 0 && previousBot != bot {
		// update_id is scoped to the Bot account. A newly approved replacement
		// Bot starts its own ordering sequence.
		_, e = tx.ExecContext(ctx, `UPDATE channel_index_enrollments SET membership_event_at=0,membership_update_id=0 WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND main_bot_id=? AND revision=?`, m.tid, cid, id, bot, v.Revision)
		if e != nil {
			return Enrollment{}, e
		}
	}
	if e = audit.AppendTenantTx(ctx, tx, audit.Entry{Action: "channel_index." + action, Actor: m.uid, Target: id, Success: true}); e != nil {
		return Enrollment{}, e
	}
	return v, tx.Commit()
}

// Private enrollment, current source binding, owner account and tenant must all
// still exist. Public readers additionally require the separate publication grant.
func (s *Store) current(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, mainBotID int64, public bool) (Enrollment, error) {
	tc, e := tenant.RequireContext(ctx)
	if e != nil || tc.TenantID != chat.TenantID || tc.CommunityID != "" && tc.CommunityID != chat.CommunityID || chat.ID == "" || chat.CommunityID == "" || mainBotID <= 0 {
		return Enrollment{}, ErrInactive
	}
	tid := tc.TenantID
	q := "SELECT " + fields + ` FROM channel_index_enrollments e JOIN managed_chats m ON m.tenant_id=e.tenant_id AND m.community_id=e.community_id AND m.id=e.managed_chat_id AND m.telegram_chat_id=e.telegram_chat_id AND m.enabled=TRUE AND m.chat_type='channel'
 JOIN communities c ON c.id=m.community_id AND c.tenant_id=m.tenant_id JOIN tenants t ON t.id=c.tenant_id AND t.status='active'
 JOIN platform_users u ON u.id=e.creator_user_id AND u.status='active'
 JOIN tenant_members tm ON tm.tenant_id=e.tenant_id AND tm.user_id=u.id AND tm.status='active'
 JOIN user_identities i ON i.user_id=u.id AND i.provider='telegram_oidc' AND HEX(i.subject)=HEX(CAST(e.creator_telegram_id AS CHAR)) AND NOT EXISTS(SELECT 1 FROM user_identities other WHERE other.user_id=i.user_id AND other.provider=i.provider AND other.id<>i.id)
 LEFT JOIN team_community_grants cg ON cg.tenant_id=tm.tenant_id AND cg.community_id=c.id AND cg.user_id=tm.user_id
 WHERE e.tenant_id=? AND e.community_id=? AND e.managed_chat_id=? AND e.telegram_chat_id=? AND e.main_bot_id=? AND e.enabled=TRUE
 AND (tm.role IN ('tenant_owner','tenant_admin') OR (tm.role='community_member' AND cg.role='community_admin'))`
	if public {
		q += " AND e.public_consent=TRUE AND e.public_username<>''"
	}
	args := []any{tid, chat.CommunityID, chat.ID, chat.TelegramChatID, mainBotID}
	var row *sql.Row
	if tx == nil {
		row = s.db.QueryRowContext(ctx, q, args...)
	} else {
		if tx.TenantID() != tid || tx.CommunityID() != "" && tx.CommunityID() != chat.CommunityID {
			return Enrollment{}, ErrInactive
		}
		if s.dialect == database.DialectMySQL {
			q += " FOR SHARE"
		}
		row, e = tx.QueryRowContext(ctx, q, args...)
		if e != nil {
			return Enrollment{}, e
		}
	}
	var v Enrollment
	e = row.Scan(v.dest()...)
	if errors.Is(e, sql.ErrNoRows) {
		return Enrollment{}, ErrInactive
	}
	return v, e
}
func (s *Store) Current(ctx context.Context, chat tenant.ManagedChat, mainBotID int64, public bool) (Enrollment, error) {
	return s.current(ctx, nil, chat, mainBotID, public)
}
func (s *Store) GateCurrent(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, mainBotID int64, public bool) (Enrollment, error) {
	if tx == nil {
		return Enrollment{}, ErrInvalid
	}
	return s.current(ctx, tx, chat, mainBotID, public)
}
func (s *Store) Gate(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, mainBotID, revision int64, public bool) error {
	v, e := s.GateCurrent(ctx, tx, chat, mainBotID, public)
	if e != nil {
		return e
	}
	if revision <= 0 || v.Revision != revision {
		return ErrConflict
	}
	return nil
}
func (s *Store) Admit(ctx context.Context, chat tenant.ManagedChat, mainBotID int64, public bool, verify Verifier) (Enrollment, error) {
	v, e := s.Current(ctx, chat, mainBotID, public)
	if e != nil {
		return Enrollment{}, e
	}
	proof, e := checkProof(ctx, verify, v.TelegramChatID, mainBotID, v.CreatorTelegramID)
	if e != nil {
		return Enrollment{}, e
	}
	if public && (proof.PublicUsername == "" || proof.PublicUsername != v.PublicUsername) {
		return Enrollment{}, ErrTelegram
	}
	fresh, e := s.Current(ctx, chat, mainBotID, public)
	if e != nil {
		return Enrollment{}, e
	}
	if fresh.Revision != v.Revision {
		return Enrollment{}, ErrConflict
	}
	return fresh, nil
}
