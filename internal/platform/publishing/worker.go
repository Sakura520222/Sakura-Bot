// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package publishing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const receiptLease = 90 * time.Second

type claim struct {
	ID, Tenant, Community, Asset, Actor string
	Revision                            int64
	Message                             []byte
}

type Delivery struct {
	PublicationID string
	CommunityID   string
	AssetID       string
	ChatID        int64
	Revision      int64
	Message       Message
}

type Outcome struct {
	State      string
	Code       string
	MessageID  int64
	RetryAfter time.Duration
}

// take fences the delivery attempt before the first network call. A worker
// that disappears while sending leaves an unknown receipt rather than a retry.
func (s *Store) take(ctx context.Context) (*claim, bool, error) {
	tx, err := s.db.Raw().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	var job claim
	//nolint:tenantsql -- a platform worker discovers one expired lease before applying its tenant scope
	err = tx.QueryRowContext(ctx, `SELECT id,tenant_id,community_id,revision FROM scheduled_publications
		WHERE state='sending' AND lease_until<=? ORDER BY lease_until,id LIMIT 1 FOR UPDATE SKIP LOCKED`, now).
		Scan(&job.ID, &job.Tenant, &job.Community, &job.Revision)
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE scheduled_publications
			SET state='unknown',result_code='unconfirmed_send',lease_until=0,updated_at=?,revision=revision+1
			WHERE tenant_id=? AND community_id=? AND id=? AND revision=? AND state='sending'`,
			now, job.Tenant, job.Community, job.ID, job.Revision)
		if err != nil {
			return nil, false, err
		}
		return nil, true, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	//nolint:tenantsql -- a platform worker discovers one due job before applying its tenant scope
	err = tx.QueryRowContext(ctx, `SELECT id,tenant_id,community_id,managed_chat_id,actor_id,revision,message_json
		FROM scheduled_publications WHERE state='scheduled' AND next_attempt<=? AND publish_at<=?
		ORDER BY next_attempt,id LIMIT 1 FOR UPDATE SKIP LOCKED`, now, now).
		Scan(&job.ID, &job.Tenant, &job.Community, &job.Asset, &job.Actor, &job.Revision, &job.Message)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE scheduled_publications
		SET state='sending',lease_until=?,revision=revision+1,updated_at=?
		WHERE tenant_id=? AND community_id=? AND id=? AND revision=? AND state='scheduled'`,
		now+receiptLease.Milliseconds(), now, job.Tenant, job.Community, job.ID, job.Revision)
	if err := expectChange(result, err); err != nil {
		return nil, false, err
	}
	job.Revision++
	return &job, true, tx.Commit()
}

func (s *Store) Process(ctx context.Context, deliver func(context.Context, Delivery) Outcome) (bool, error) {
	job, worked, err := s.take(ctx)
	if err != nil || job == nil {
		return worked, err
	}
	work, cancel := context.WithTimeout(tenant.WithContext(ctx, tenant.Context{
		TenantID: job.Tenant, CommunityID: job.Community, ActorID: job.Actor,
	}), 30*time.Second)
	out := Outcome{State: Failed, Code: "invalid_content"}
	var msg Message
	if json.Unmarshal(job.Message, &msg) == nil && msg.Text != "" {
		chat, authErr := s.Target(work, job.Community, job.Asset)
		switch {
		case errors.Is(authErr, ErrDenied):
			out = Outcome{State: Failed, Code: "authorization_revoked"}
		case errors.Is(authErr, ErrMissing):
			out = Outcome{State: Failed, Code: "channel_unavailable"}
		case authErr != nil:
			out = Outcome{State: Scheduled, Code: "authorization_unavailable", RetryAfter: 5 * time.Second}
		default:
			out = deliver(work, Delivery{
				PublicationID: job.ID, CommunityID: job.Community, AssetID: job.Asset,
				ChatID: chat, Revision: job.Revision, Message: msg,
			})
		}
	}
	cancel()
	finish, stop := context.WithTimeout(
		tenant.WithContext(context.WithoutCancel(ctx), tenant.Context{TenantID: job.Tenant}), 5*time.Second,
	)
	defer stop()
	return true, s.complete(finish, *job, out)
}

func (s *Store) ConfirmDelivery(ctx context.Context, delivery Delivery) (int64, error) {
	var chat int64
	err := s.inCommunity(ctx, delivery.CommunityID, func(tx *database.TenantTx, tc tenant.Context) error {
		row, err := tx.QueryRowContext(ctx, `SELECT id FROM scheduled_publications
			WHERE tenant_id=? AND community_id=? AND id=? AND managed_chat_id=? AND actor_id=?
			AND state='sending' AND revision=? AND lease_until>? FOR SHARE`,
			tc.TenantID, delivery.CommunityID, delivery.PublicationID, delivery.AssetID, tc.ActorID,
			delivery.Revision, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		var id string
		if err := row.Scan(&id); errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		} else if err != nil {
			return err
		}
		chat, err = publicationTarget(ctx, tx, tc.TenantID, delivery.CommunityID, delivery.AssetID)
		return err
	})
	return chat, err
}

func (s *Store) complete(ctx context.Context, job claim, out Outcome) error {
	now := time.Now()
	next := now.UnixMilli()
	switch out.State {
	case Scheduled:
		if out.RetryAfter <= 0 {
			out = Outcome{State: Unknown, Code: "unconfirmed_send"}
		} else {
			next = now.Add(out.RetryAfter).UnixMilli()
		}
	case Published:
		if out.MessageID <= 0 {
			out = Outcome{State: Unknown, Code: "unconfirmed_send"}
		}
	case Failed, Unknown:
	default:
		out = Outcome{State: Unknown, Code: "unconfirmed_send"}
	}
	_, err := s.db.Scoped().ExecContext(ctx, `UPDATE scheduled_publications
		SET state=?,result_code=?,telegram_message_id=?,lease_until=0,next_attempt=?,updated_at=?,revision=revision+1
		WHERE tenant_id=? AND community_id=? AND id=? AND revision=? AND state='sending'`,
		out.State, out.Code, out.MessageID, next, now.UnixMilli(), job.Tenant, job.Community, job.ID, job.Revision)
	return err
}
