// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package managedguard

import (
	"context"
	"database/sql"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func evaluate(p Policy, m Message) *guard.Match {
	return guard.NewMatcher().MatchMessageAndLinks(&mtproto.IncomingMessage{Text: m.Text, Entities: m.Entities}, guard.GuardGroup{MessageFilter: true, Rules: p.Rules})
}

// Observe keeps matching evidence and, for clean edits, only a version marker.
// A duplicate of a queued observation returns the same case so an interrupted
// inbox insert can be retried. Paused or unbound chats never enter this path.
func (s *Store) Observe(ctx context.Context, chat tenant.ManagedChat, m Message) (*Case, error) {
	return s.observe(ctx, chat, m, false)
}

// ObserveWebhook can return a lock conflict so the receiver can ask Telegram
// to retry instead of holding a database connection through a moderation RPC.
func (s *Store) ObserveWebhook(ctx context.Context, chat tenant.ManagedChat, m Message) (*Case, error) {
	return s.observe(ctx, chat, m, true)
}

func (s *Store) observe(ctx context.Context, chat tenant.ManagedChat, m Message, nowait bool) (*Case, error) {
	p, err := s.Policy(ctx, chat)
	if err != nil {
		return nil, err
	}
	if p.Mode == "off" || m.Published < p.EnabledSince || m.ID <= 0 || m.Sender <= 0 || m.Update <= 0 || m.Bot <= 0 || m.Changed < m.Published {
		return nil, nil
	}
	var pending *Case
	err = s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lockChat(ctx, tx, chat, nowait); err != nil {
			return err
		}
		current, err := readPolicy(ctx, tx, chat)
		if err != nil {
			return err
		}
		if current.Mode == "off" || m.Published < current.EnabledSince {
			return nil
		}
		p = current
		subject, err := s.classifySubject(ctx, tx, chat, m.Sender, false)
		if err != nil {
			return err
		}
		var hit *guard.Match
		switch subject {
		case Block:
			hit = &guard.Match{Target: "sender", RuleID: "tenant_block"}
		case Exempt:
		default:
			hit = evaluate(current, m)
		}
		if hit == nil && !m.Edited {
			return nil
		}
		c, err := getCase(ctx, tx, chat, m.ID)
		exists := err == nil
		if !exists && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if exists && (m.Changed < c.Changed || m.Changed == c.Changed && m.Update <= c.Update) {
			if m.Bot == c.Bot && m.Update == c.Update && c.Status == "queued" && c.Revision == p.Revision {
				pending = &c
			}
			return nil
		}
		if exists && (c.Status == "deleted" || c.Status == "absent") {
			return nil
		}
		var status, rule, target, evidence string
		if hit != nil {
			status = "recorded"
			if p.Mode == "delete" {
				status = "queued"
			}
			rule, target = hit.RuleID, hit.Target
			runes := []rune(hit.Snippet)
			evidence = string(runes[:min(192, len(runes))])
		} else if exists && c.Status != "clean" {
			status = "cleared"
			rule, target = c.RuleID, c.Target
		} else {
			status = "clean"
		}
		if !exists {
			c.ID = database.NewUUIDv7Hex()
		}
		c = Case{ID: c.ID, MessageID: m.ID, Sender: m.Sender, Bot: m.Bot, Update: m.Update, Changed: m.Changed, Revision: p.Revision,
			RuleID: rule, Target: target, Evidence: evidence, Status: status, UpdatedAt: s.now().Unix()}
		if exists {
			_, err = tx.ExecContext(ctx, `UPDATE managed_guard_cases SET sender_id=?,bot_id=?,update_id=?,source_time=?,policy_revision=?,rule_id=?,target=?,evidence=?,status=?,reviewed=FALSE,updated_at=? WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND message_id=?`,
				c.Sender, c.Bot, c.Update, c.Changed, c.Revision, c.RuleID, c.Target, c.Evidence, c.Status, c.UpdatedAt, chat.TenantID, chat.CommunityID, chat.ID, c.MessageID)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO managed_guard_cases (tenant_id,community_id,managed_chat_id,id,message_id,sender_id,bot_id,update_id,source_time,policy_revision,rule_id,target,evidence,status,reviewed,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,FALSE,?)`,
				chat.TenantID, chat.CommunityID, chat.ID, c.ID, c.MessageID, c.Sender, c.Bot, c.Update, c.Changed, c.Revision, c.RuleID, c.Target, c.Evidence, c.Status, c.UpdatedAt)
		}
		if err != nil {
			return err
		}
		if status == "queued" {
			pending = &c
		}
		if status == "clean" {
			return nil
		}
		return s.audit(ctx, tx, chat, "case."+status, c.ID, c.Revision)
	})
	return pending, err
}

func (s *Store) Pending(ctx context.Context, chat tenant.ManagedChat, id string, msg, bot, update int64) (*Case, error) {
	if err := scope(ctx, chat); err != nil {
		return nil, err
	}
	c, err := getCase(ctx, s.db, chat, msg)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if c.ID != id || c.Bot != bot || c.Update != update || c.Status != "queued" {
		return nil, nil
	}
	return &c, nil
}

// Complete locks the original binding against simultaneous revocation and the
// case against newer edits. The callback may only delete this exact message.
// Telegram treats a repeated delete as "not found" after an interrupted commit.
func (s *Store) Complete(ctx context.Context, chat tenant.ManagedChat, claim Case, act func() (string, error)) error {
	if err := scope(ctx, chat); err != nil {
		return err
	}
	return s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lock(ctx, tx, chat); err != nil {
			return err
		}
		c, err := getCase(ctx, tx, chat, claim.MessageID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if c.Status != "queued" || c.ID != claim.ID || c.Update != claim.Update || c.Sender != claim.Sender || c.Bot != claim.Bot {
			return nil
		}
		p, err := readPolicy(ctx, tx, chat)
		if err != nil {
			return err
		}
		status := "superseded"
		if p.Mode == "delete" && p.Revision == c.Revision {
			subject, e := s.classifySubject(ctx, tx, chat, c.Sender, true)
			if e != nil {
				return e
			}
			switch {
			case subject == Exempt:
				status = "exempt"
			case c.RuleID == "tenant_block" && subject != Block:
				status = "superseded"
			default:
				status, err = act()
			}
			if err != nil {
				return err
			}
			switch status {
			case "deleted", "absent", "exempt", "denied", "unverified", "superseded":
			default:
				return ErrPolicy
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE managed_guard_cases SET status=?,updated_at=? WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=?`, status, s.now().Unix(), chat.TenantID, chat.CommunityID, chat.ID, c.ID)
		if err != nil {
			return err
		}
		return s.audit(ctx, tx, chat, "case."+status, c.ID, c.Revision)
	})
}

func (s *Store) Review(ctx context.Context, chat tenant.ManagedChat, id string, updateID int64) error {
	if err := scope(ctx, chat); err != nil {
		return err
	}
	return s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lock(ctx, tx, chat); err != nil {
			return err
		}
		row, err := tx.QueryRowContext(ctx, "SELECT "+caseFields+" FROM managed_guard_cases WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=? AND status<>'clean'", chat.TenantID, chat.CommunityID, chat.ID, id)
		if err != nil {
			return err
		}
		c, err := readCase(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAsset
		}
		if err != nil {
			return err
		}
		if c.Update != updateID {
			return ErrConflict
		}
		if c.Reviewed {
			return nil
		}
		if c.Status == "queued" {
			c.Status = "dismissed"
		}
		_, err = tx.ExecContext(ctx, `UPDATE managed_guard_cases SET reviewed=TRUE,status=?,updated_at=? WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=?`, c.Status, s.now().Unix(), chat.TenantID, chat.CommunityID, chat.ID, id)
		if err != nil {
			return err
		}
		return s.audit(ctx, tx, chat, "case.reviewed", c.ID, c.Revision)
	})
}

func (s *Store) ReviewMessage(ctx context.Context, chat tenant.ManagedChat, msg int64) error {
	if err := scope(ctx, chat); err != nil {
		return err
	}
	c, err := getCase(ctx, s.db, chat, msg)
	if errors.Is(err, sql.ErrNoRows) || err == nil && c.Status == "clean" {
		return ErrAsset
	}
	if err != nil {
		return err
	}
	return s.Review(ctx, chat, c.ID, c.Update)
}
