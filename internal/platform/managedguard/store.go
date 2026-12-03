// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package managedguard

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	ErrPolicy   = errors.New("invalid managed group policy")
	ErrConflict = errors.New("managed group policy version changed")
	ErrAsset    = errors.New("managed group unavailable")
	ruleID      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

type Store struct {
	db      *database.ScopedDB
	dialect database.Dialect
	now     func() time.Time
}

func New(db *database.ScopedDB, dialect database.Dialect) *Store {
	return &Store{db: db, dialect: dialect, now: time.Now}
}

type Policy struct {
	Mode         string            `json:"mode"`
	Revision     int64             `json:"revision"`
	EnabledSince int64             `json:"enabled_since"`
	Rules        []guard.GuardRule `json:"rules"`
}
type Message struct {
	ID, Sender, Bot, Update, Published, Changed int64
	Edited                                      bool
	Text                                        string
	Entities                                    []mtproto.EntitySpan
}
type Case struct {
	ID        string `json:"id"`
	MessageID int64  `json:"message_id"`
	Sender    int64  `json:"sender_id"`
	Bot       int64  `json:"-"`
	Update    int64  `json:"update_id"`
	Changed   int64  `json:"-"`
	Revision  int64  `json:"policy_revision"`
	RuleID    string `json:"rule_id"`
	Target    string `json:"target"`
	Evidence  string `json:"evidence"`
	Status    string `json:"status"`
	Reviewed  bool   `json:"reviewed"`
	UpdatedAt int64  `json:"updated_at"`
}
type Audit struct {
	Actor    string `json:"actor"`
	Event    string `json:"event"`
	CaseID   string `json:"case_id"`
	Revision int64  `json:"policy_revision"`
	At       int64  `json:"occurred_at"`
}

type reader interface {
	QueryRowContext(context.Context, string, ...any) (*sql.Row, error)
}

func scope(ctx context.Context, chat tenant.ManagedChat) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if tid != chat.TenantID {
		return tenant.ErrCrossTenantAccess
	}
	if !chat.Enabled || chat.ID == "" || chat.CommunityID == "" || chat.TelegramChatID >= 0 || (chat.ChatType != tenant.ChatTypeGroup && chat.ChatType != tenant.ChatTypeSupergroup) {
		return ErrAsset
	}
	return nil
}
func (s *Store) lock(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat) error {
	return s.lockChat(ctx, tx, chat, false)
}

func (s *Store) lockChat(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, nowait bool) error {
	q := `SELECT id FROM managed_chats WHERE tenant_id=? AND community_id=? AND id=? AND telegram_chat_id=? AND chat_type IN ('group','supergroup') AND enabled=TRUE AND EXISTS (SELECT 1 FROM tenants WHERE id=? AND status='active')`
	if s.dialect == database.DialectMySQL {
		q += " FOR UPDATE"
		if nowait {
			q += " NOWAIT"
		}
	}
	row, err := tx.QueryRowContext(ctx, q, chat.TenantID, chat.CommunityID, chat.ID, chat.TelegramChatID, chat.TenantID)
	if err != nil {
		return err
	}
	var id string
	err = row.Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAsset
	}
	return err
}
func readPolicy(ctx context.Context, db reader, chat tenant.ManagedChat) (Policy, error) {
	p := Policy{Mode: "off", Rules: []guard.GuardRule{}}
	row, err := db.QueryRowContext(ctx, `SELECT mode,revision,enabled_since,rules_json FROM managed_guard_policies WHERE tenant_id=? AND community_id=? AND managed_chat_id=?`, chat.TenantID, chat.CommunityID, chat.ID)
	if err != nil {
		return p, err
	}
	var raw string
	err = row.Scan(&p.Mode, &p.Revision, &p.EnabledSince, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	err = json.Unmarshal([]byte(raw), &p.Rules)
	return p, err
}
func (s *Store) Policy(ctx context.Context, chat tenant.ManagedChat) (Policy, error) {
	if err := scope(ctx, chat); err != nil {
		return Policy{}, err
	}
	return readPolicy(ctx, s.db, chat)
}
func validate(p Policy) error {
	if p.Mode != "off" && p.Mode != "observe" && p.Mode != "delete" || p.Revision < 0 || len(p.Rules) > 24 {
		return ErrPolicy
	}
	ids := map[string]bool{}
	for _, r := range p.Rules {
		if !ruleID.MatchString(r.ID) || ids[r.ID] || r.Target != "message" && r.Target != "link" || r.Kind != "keyword" && r.Kind != "regex" || r.Action != "delete" ||
			utf8.RuneCountInString(r.Value) > 128 || strings.TrimSpace(r.Value) == "" {
			return ErrPolicy
		}
		ids[r.ID] = true
		if r.Kind == "keyword" && guard.NormalizeText(r.Value) == "" {
			return ErrPolicy
		}
		if r.Kind == "regex" {
			re, err := regexp.Compile(r.Value)
			if err != nil || re.MatchString("") {
				return ErrPolicy
			}
		}
	}
	return nil
}
func (s *Store) audit(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, event, caseID string, revision int64) error {
	tc, _ := tenant.FromContext(ctx)
	_, err := tx.ExecContext(ctx, `INSERT INTO managed_guard_audit (tenant_id,community_id,managed_chat_id,id,actor,event,case_id,policy_revision,occurred_at) VALUES (?,?,?,?,?,?,?,?,?)`, chat.TenantID, chat.CommunityID, chat.ID, database.NewUUIDv7Hex(), tc.ActorID, event, caseID, revision, s.now().Unix())
	return err
}
func (s *Store) Configure(ctx context.Context, chat tenant.ManagedChat, p Policy) (Policy, error) {
	if err := scope(ctx, chat); err != nil {
		return Policy{}, err
	}
	if err := validate(p); err != nil {
		return Policy{}, err
	}
	if p.Rules == nil {
		p.Rules = []guard.GuardRule{}
	}
	raw, err := json.Marshal(p.Rules)
	if err != nil {
		return Policy{}, err
	}
	err = s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lock(ctx, tx, chat); err != nil {
			return err
		}
		old, err := readPolicy(ctx, tx, chat)
		if err != nil {
			return err
		}
		if old.Revision != p.Revision {
			return ErrConflict
		}
		p.Revision++
		p.EnabledSince = old.EnabledSince
		if p.Mode != "off" && old.Mode == "off" {
			p.EnabledSince = s.now().Unix()
		}
		if old.Revision == 0 {
			_, err = tx.ExecContext(ctx, `INSERT INTO managed_guard_policies (tenant_id,community_id,managed_chat_id,revision,enabled_since,mode,rules_json) VALUES (?,?,?,?,?,?,?)`, chat.TenantID, chat.CommunityID, chat.ID, p.Revision, p.EnabledSince, p.Mode, string(raw))
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE managed_guard_policies SET revision=?,enabled_since=?,mode=?,rules_json=? WHERE tenant_id=? AND community_id=? AND managed_chat_id=?`, p.Revision, p.EnabledSince, p.Mode, string(raw), chat.TenantID, chat.CommunityID, chat.ID)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE managed_guard_cases SET status='superseded',updated_at=? WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND status='queued'`, s.now().Unix(), chat.TenantID, chat.CommunityID, chat.ID)
		if err != nil {
			return err
		}
		return s.audit(ctx, tx, chat, "policy."+p.Mode, "", p.Revision)
	})
	return p, err
}

const caseFields = "id,message_id,sender_id,bot_id,update_id,source_time,policy_revision,rule_id,target,evidence,status,reviewed,updated_at"

type scanner interface{ Scan(...any) error }

func readCase(row scanner, extra ...any) (Case, error) {
	var c Case
	cols := []any{&c.ID, &c.MessageID, &c.Sender, &c.Bot, &c.Update, &c.Changed, &c.Revision, &c.RuleID, &c.Target, &c.Evidence, &c.Status, &c.Reviewed, &c.UpdatedAt}
	err := row.Scan(append(cols, extra...)...)
	return c, err
}
func getCase(ctx context.Context, db reader, chat tenant.ManagedChat, msg int64) (Case, error) {
	row, err := db.QueryRowContext(ctx, "SELECT "+caseFields+" FROM managed_guard_cases WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND message_id=?", chat.TenantID, chat.CommunityID, chat.ID, msg)
	if err != nil {
		return Case{}, err
	}
	return readCase(row)
}
func (s *Store) Cases(ctx context.Context, chat tenant.ManagedChat) ([]Case, error) {
	if err := scope(ctx, chat); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+caseFields+`,(SELECT q.status FROM telegram_webhook_inbox q WHERE q.account_id='main' AND q.bot_id=c.bot_id AND q.update_id=c.update_id AND q.tenant_id=c.tenant_id) FROM managed_guard_cases c WHERE c.tenant_id=? AND c.community_id=? AND c.managed_chat_id=? AND c.status<>'clean' ORDER BY c.updated_at DESC,c.id DESC LIMIT 50`, chat.TenantID, chat.CommunityID, chat.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cases := []Case{}
	for rows.Next() {
		var delivery sql.NullString
		c, err := readCase(rows, &delivery)
		if c.Status == "queued" {
			if delivery.String == "failed" {
				c.Status = "failed"
			} else if delivery.String == "expired" || c.UpdatedAt < s.now().Add(-24*time.Hour).Unix() {
				c.Status = "expired"
			}
		}
		if err != nil {
			return nil, err
		}
		cases = append(cases, c)
	}
	return cases, rows.Err()
}
func (s *Store) Audit(ctx context.Context, chat tenant.ManagedChat) ([]Audit, error) {
	if err := scope(ctx, chat); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT actor,event,case_id,policy_revision,occurred_at FROM managed_guard_audit WHERE tenant_id=? AND community_id=? AND managed_chat_id=? ORDER BY id DESC LIMIT 50`, chat.TenantID, chat.CommunityID, chat.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Audit{}
	for rows.Next() {
		var a Audit
		if err := rows.Scan(&a.Actor, &a.Event, &a.CaseID, &a.Revision, &a.At); err != nil {
			return nil, err
		}
		items = append(items, a)
	}
	return items, rows.Err()
}
