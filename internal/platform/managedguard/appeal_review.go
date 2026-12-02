// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package managedguard

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type AppealReview struct {
	ID, AppealID        string
	Actor               string
	TelegramActor       int64
	Bot, Revision       int64
	Action, Reason      string
	Status, Result      string
	Lease               string
	DispatchUnconfirmed bool
}

const appealReviewFields = "id,appeal_id,actor_id,telegram_actor,bot_id,revision,action,reason,status,result_code,lease_id,unban_armed"

func scanAppealReview(row scanner) (AppealReview, error) {
	var d AppealReview
	err := row.Scan(&d.ID, &d.AppealID, &d.Actor, &d.TelegramActor, &d.Bot, &d.Revision,
		&d.Action, &d.Reason, &d.Status, &d.Result, &d.Lease, &d.DispatchUnconfirmed)
	return d, err
}

func scopedAppealReview(ctx context.Context, q reader, c tenant.ManagedChat, appeal, id string) (AppealReview, error) {
	row, err := q.QueryRowContext(ctx, "SELECT "+appealReviewFields+" FROM managed_guard_appeal_reviews WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND appeal_id=? AND id=?",
		c.TenantID, c.CommunityID, c.ID, appeal, id)
	if err != nil {
		return AppealReview{}, err
	}
	return scanAppealReview(row)
}

func (s *Store) QueueAppealReview(ctx context.Context, c tenant.ManagedChat, id string, telegramActor, bot int64, input guard.MemberAppealDecision) (AppealReview, error) {
	if err := scope(ctx, c); err != nil {
		return AppealReview{}, err
	}
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return AppealReview{}, err
	}
	input.Reason = strings.TrimSpace(input.Reason)
	if !appealID.MatchString(id) || !appealID.MatchString(input.Key) || !appealID.MatchString(tc.ActorID) ||
		input.Revision <= 0 || telegramActor <= 0 || bot <= 0 || input.Reason == "" || utf8.RuneCountInString(input.Reason) > 1000 {
		return AppealReview{}, ErrAppealInput
	}
	if input.Action != "approve" && input.Action != "reject" && input.Action != "more" {
		return AppealReview{}, ErrAppealInput
	}
	var result AppealReview
	err = s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lock(ctx, tx, c); err != nil {
			return err
		}
		a, err := appealInScope(ctx, tx, c, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAppealState
		}
		if err != nil {
			return err
		}
		row, err := tx.QueryRowContext(ctx, "SELECT "+appealReviewFields+` FROM managed_guard_appeal_reviews
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND appeal_id=? AND actor_id=? AND request_key=?`,
			c.TenantID, c.CommunityID, c.ID, id, tc.ActorID, input.Key)
		if err != nil {
			return err
		}
		result, err = scanAppealReview(row)
		if err == nil {
			if result.Revision != input.Revision || result.Action != input.Action || result.Reason != input.Reason ||
				result.Bot != bot || result.TelegramActor != telegramActor {
				return ErrAppealState
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if a.Revision != input.Revision || a.Bot != bot || a.User == telegramActor || a.Status != "pending" && a.Status != "need_info" {
			return ErrAppealState
		}
		now := s.now().UnixMilli()
		result = AppealReview{ID: database.NewUUIDv7Hex(), AppealID: id, Actor: tc.ActorID, TelegramActor: telegramActor,
			Revision: input.Revision, Bot: bot, Action: input.Action, Reason: input.Reason, Status: "pending"}
		_, err = tx.ExecContext(ctx, `INSERT INTO managed_guard_appeal_reviews
        (tenant_id,community_id,managed_chat_id,appeal_id,id,request_key,actor_id,telegram_actor,bot_id,revision,action,reason,status,available_at,created_at,updated_at)
        VALUES(?,?,?,?,?,?,?,?,?,?,?,?,'pending',?,?,?)`, c.TenantID, c.CommunityID, c.ID, id, result.ID, input.Key,
			tc.ActorID, telegramActor, bot, input.Revision, input.Action, input.Reason, now, now, now)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE managed_guard_appeals SET status='executing',prompt_id=0,revision=revision+1,updated_at=?
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=?`, now, c.TenantID, c.CommunityID, c.ID, id)
		return err
	})
	return result, err
}

func (s *Store) AppealReviewStatus(ctx context.Context, c tenant.ManagedChat, id, review string) (guard.MemberAppealRequest, error) {
	if err := scope(ctx, c); err != nil {
		return guard.MemberAppealRequest{}, err
	}
	var out guard.MemberAppealRequest
	row, err := s.db.QueryRowContext(ctx, `SELECT r.id,r.status,r.result_code,a.status,IF(r.status='done',r.reason,'') FROM managed_guard_appeal_reviews r
        JOIN managed_guard_appeals a ON a.tenant_id=r.tenant_id AND a.community_id=r.community_id AND a.managed_chat_id=r.managed_chat_id AND a.id=r.appeal_id
        WHERE r.tenant_id=? AND r.community_id=? AND r.managed_chat_id=? AND r.appeal_id=? AND r.id=?`,
		c.TenantID, c.CommunityID, c.ID, id, review)
	if err != nil {
		return out, err
	}
	err = row.Scan(&out.ID, &out.Status, &out.Error, &out.AppealStatus, &out.DecisionReason)
	return out, err
}

// ArmAppealUnban records a durable dispatch boundary. A recovered worker must
// treat the previous attempt as unconfirmed even if Telegram still reports a ban.
func (s *Store) ArmAppealUnban(ctx context.Context, c tenant.ManagedChat, claim AppealReview) error {
	return s.setAppealUnbanArmed(ctx, c, claim, true)
}

// DisarmAppealUnban is used only when the attempt is known not to have changed Telegram.
func (s *Store) DisarmAppealUnban(ctx context.Context, c tenant.ManagedChat, claim AppealReview) error {
	return s.setAppealUnbanArmed(ctx, c, claim, false)
}

func (s *Store) setAppealUnbanArmed(ctx context.Context, c tenant.ManagedChat, claim AppealReview, armed bool) error {
	if err := scope(ctx, c); err != nil {
		return err
	}
	if claim.Lease == "" || claim.Action != "approve" {
		return ErrAppealState
	}
	write, err := s.db.ExecContext(ctx, `UPDATE managed_guard_appeal_reviews SET unban_armed=?
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND appeal_id=? AND id=?
        AND status='pending' AND action='approve' AND lease_id=? AND available_at>? AND unban_armed=?`, armed,
		c.TenantID, c.CommunityID, c.ID, claim.AppealID, claim.ID, claim.Lease, s.now().UnixMilli(), !armed)
	return checkAppealWrite(write, err)
}

func (s *Store) ClaimAppealReview(ctx context.Context, c tenant.ManagedChat, id, review string, bot int64) (AppealReview, error) {
	if err := scope(ctx, c); err != nil {
		return AppealReview{}, err
	}
	var out AppealReview
	lease := database.NewUUIDv7Hex()
	now := s.now()
	err := s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lock(ctx, tx, c); err != nil {
			return err
		}
		r, err := tx.ExecContext(ctx, `UPDATE managed_guard_appeal_reviews SET lease_id=?,available_at=?
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND appeal_id=? AND id=? AND bot_id=? AND status='pending' AND available_at<=?`,
			lease, now.Add(time.Minute).UnixMilli(), c.TenantID, c.CommunityID, c.ID, id, review, bot, now.UnixMilli())
		if err := checkAppealWrite(r, err); err != nil {
			return err
		}
		out, err = scopedAppealReview(ctx, tx, c, id, review)
		return err
	})
	return out, err
}

// ApplyAppealReview serializes a decision with group ownership and ban
// changes. Validate performs fresh authorization and only-if-banned unban.
// A transport error leaves the leased request available for a later retry.
func (s *Store) ApplyAppealReview(ctx context.Context, c tenant.ManagedChat, claim AppealReview, validate func(context.Context, *database.TenantTx, Appeal) (string, error)) (string, error) {
	if err := scope(ctx, c); err != nil {
		return "", err
	}
	var result string
	err := s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lock(ctx, tx, c); err != nil {
			return err
		}
		current, err := scopedAppealReview(ctx, tx, c, claim.AppealID, claim.ID)
		if err != nil {
			return err
		}
		if current.Status != "pending" || current.Lease != claim.Lease || current.Bot != claim.Bot {
			return ErrAppealState
		}
		a, err := appealInScope(ctx, tx, c, current.AppealID)
		if err != nil {
			return err
		}
		if a.Status != "executing" || a.Revision != current.Revision+1 || a.Bot != current.Bot {
			return ErrAppealState
		}
		code, err := validate(ctx, tx, a)
		if err != nil {
			return err
		}
		now := s.now().UnixMilli()
		status := "done"
		if code != "" {
			status = "failed"
			result = "pending"
			if code == "ban_changed" || code == "bot_changed" {
				result = "superseded"
			}
		} else {
			switch current.Action {
			case "approve":
				result = "approved"
			case "reject":
				result = "rejected"
			case "more":
				result = "need_info"
			}
		}
		if result == "pending" || result == "need_info" {
			_, err = tx.ExecContext(ctx, `UPDATE managed_guard_appeals SET status=?,revision=revision+1,updated_at=?
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=?`,
				result, now, c.TenantID, c.CommunityID, c.ID, a.ID)
		} else {
			err = closeAppeal(ctx, tx, c, a, now, result)
		}
		if err != nil {
			return err
		}
		if status == "done" {
			_, err := tx.ExecContext(ctx, `UPDATE managed_guard_appeals SET decision_reason=?
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=?`,
				current.Reason, c.TenantID, c.CommunityID, c.ID, a.ID)
			if err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE managed_guard_appeal_reviews SET status=?,result_code=?,lease_id='',unban_armed=FALSE,updated_at=?
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND appeal_id=? AND id=?`,
			status, code, now, c.TenantID, c.CommunityID, c.ID, a.ID, current.ID)
		return err
	})
	return result, err
}
