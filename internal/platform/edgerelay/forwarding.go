// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgerelay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
)

const forwardSource = "source"
const forwardMedia = "media"
const forwardPreparing = "preparing"
const forwardUploading = "uploading"
const forwardLeaseTTL = 2 * time.Minute

type ForwardWork struct {
	Lease
	Kind      string                      `json:"kind"`
	Rule      string                      `json:"rule_id"`
	Chat      int64                       `json:"telegram_chat_id,string"`
	Username  string                      `json:"username"`
	Since     int64                       `json:"since"`
	PTS       int64                       `json:"pts,omitempty"`
	Backfill  distribution.BackfillCursor `json:"backfill,omitempty"`
	IDs       []int64                     `json:"ids,omitempty"`
	Message   int64                       `json:"message_id,omitempty"`
	MediaKind string                      `json:"media_kind,omitempty"`
	MediaID   string                      `json:"media_unique_id,omitempty"`
}

type forwardPlan struct {
	Work   ForwardWork
	Source *distribution.EdgeSourceCheckpoint
	Media  *distribution.EdgeMediaCheckpoint
}

func (s *Store) PullForward(ctx context.Context, p Principal, instance string, dist *distribution.Store, bot int64, media *mediaassets.Store) (*ForwardWork, error) {
	if !ID.MatchString(instance) || dist == nil || bot <= 0 {
		return nil, ErrInput
	}
	c := p.ctx(ctx)
	if err := s.available(c, p.Tenant); err != nil {
		return nil, err
	}
	var reserved Lease
	var existing *ForwardWork
	err := s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, err := s.lockDevice(c, tx, p)
		if err != nil || h.next > h.now {
			return err
		}
		if h.until > h.now && h.job != "" {
			if h.holder != instance || (h.forwardKind != forwardSource && h.forwardKind != forwardMedia) {
				return nil
			}
			plan, err := s.forwardPlan(c, tx, p, h)
			if err != nil {
				return err
			}
			existing = &plan.Work
			return nil
		}
		job, err := randomHex()
		if err != nil {
			return err
		}
		fence, err := randomHex()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(c, `UPDATE edge_relay_devices SET holder=?,fence=?,current_job=?,lease_until=?,forward_kind=?,forward_plan=NULL
 WHERE tenant_id=? AND id=? AND generation=?`, instance, fence, job, h.now+forwardLeaseTTL.Milliseconds(), forwardPreparing, p.Tenant, p.ID, p.Generation)
		if err == nil {
			reserved = Lease{Job: job, Instance: instance, Fence: fence}
		}
		return err
	})
	if err != nil || existing != nil || reserved.Job == "" {
		return existing, err
	}
	keep := false
	defer func() {
		if !keep {
			release, cancel := context.WithTimeout(context.WithoutCancel(c), LeaseTTL/10)
			defer cancel()
			_ = s.releaseForward(release, p, reserved)
		}
	}()

	plan, err := s.pickForward(c, p, reserved, dist, bot, media)
	if err != nil || plan == nil {
		return nil, err
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	err = s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, err := s.lockDevice(c, tx, p)
		if err != nil {
			return err
		}
		if !matchesForward(h, reserved) || h.forwardKind != forwardPreparing {
			return ErrConflict
		}
		_, err = tx.ExecContext(c, `UPDATE edge_relay_devices SET forward_kind=?,forward_plan=?,lease_until=?
 WHERE tenant_id=? AND id=? AND generation=? AND current_job=?`, plan.Work.Kind, payload, h.now+forwardLeaseTTL.Milliseconds(), p.Tenant, p.ID, p.Generation, reserved.Job)
		return err
	})
	if err != nil {
		return nil, err
	}
	keep = true
	return &plan.Work, nil
}

func (s *Store) pickForward(ctx context.Context, p Principal, lease Lease, dist *distribution.Store, bot int64, media *mediaassets.Store) (*forwardPlan, error) {
	source, err := dist.ClaimEdgeReconciliation(ctx, bot, p.ID)
	if err != nil {
		return nil, err
	}
	if source != nil {
		w := ForwardWork{Lease: lease, Kind: forwardSource, Rule: source.Rule.ID, Chat: source.Rule.SourceChat,
			Username: source.Rule.External.Username, Since: source.Rule.Since, PTS: source.PTS, Backfill: source.Backfill}
		if source.Backfill.PTS != 0 {
			w.IDs, err = dist.BackfillIDs(ctx, *source)
			if err != nil {
				return nil, err
			}
		}
		c := source.EdgeCheckpoint()
		return &forwardPlan{Work: w, Source: &c}, nil
	}
	m, err := dist.NextEdgeMedia(ctx, p.ID, bot)
	if err != nil || m == nil {
		return nil, err
	}
	if media == nil {
		err = dist.FinishExternalMedia(ctx, *m, "", distribution.Outcome{Status: "failed", Code: "external_media_storage"}, s.finishForwardGuard(p, lease, forwardPreparing, 0))
		return nil, err
	}
	c := m.EdgeCheckpoint()
	return &forwardPlan{Work: ForwardWork{Lease: lease, Kind: forwardMedia, Rule: m.Rule.ID, Chat: m.Rule.SourceChat, Username: m.Rule.External.Username,
		Since: m.Rule.Since, Message: c.Source, MediaKind: c.Kind, MediaID: c.Unique}, Media: &c}, nil
}

func matchesForward(h held, lease Lease) bool {
	return h.until > h.now && lease.Job == h.job && lease.Instance == h.holder && lease.Fence == h.fence &&
		ID.MatchString(lease.Job) && ID.MatchString(lease.Instance) && ID.MatchString(lease.Fence)
}

func (s *Store) forwardPlan(ctx context.Context, tx *database.TenantTx, p Principal, h held) (*forwardPlan, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT forward_plan FROM edge_relay_devices WHERE tenant_id=? AND id=? AND generation=? AND current_job=?`, p.Tenant, p.ID, p.Generation, h.job)
	if err != nil {
		return nil, err
	}
	var payload []byte
	if err = row.Scan(&payload); err != nil {
		return nil, err
	}
	var plan forwardPlan
	if json.Unmarshal(payload, &plan) != nil || !matchesForward(h, plan.Work.Lease) {
		return nil, ErrConflict
	}
	if h.forwardKind != plan.Work.Kind && !(h.forwardKind == forwardUploading && plan.Work.Kind == forwardMedia) {
		return nil, ErrConflict
	}
	return &plan, nil
}

func (s *Store) readForward(ctx context.Context, p Principal, lease Lease) (*forwardPlan, error) {
	c := p.ctx(ctx)
	var plan *forwardPlan
	err := s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, err := s.lockDevice(c, tx, p)
		if err != nil {
			return err
		}
		if !matchesForward(h, lease) || (h.forwardKind != forwardSource && h.forwardKind != forwardMedia) {
			return ErrConflict
		}
		plan, err = s.forwardPlan(c, tx, p, h)
		return err
	})
	return plan, err
}

func (s *Store) GuardForward(ctx context.Context, p Principal, lease Lease, dist *distribution.Store) error {
	c := p.ctx(ctx)
	if err := s.available(c, p.Tenant); err != nil {
		return err
	}
	plan, err := s.readForward(c, p, lease)
	if err != nil {
		return err
	}
	switch plan.Work.Kind {
	case forwardSource:
		if plan.Source == nil {
			return ErrConflict
		}
		_, err = dist.ResumeEdgeSource(c, p.ID, *plan.Source)
	case forwardMedia:
		if plan.Media == nil {
			return ErrConflict
		}
		_, err = dist.ResumeEdgeMedia(c, p.ID, *plan.Media)
	}
	return edgeWorkError(err)
}

func edgeWorkError(err error) error {
	switch {
	case errors.Is(err, distribution.ErrMissing), errors.Is(err, distribution.ErrConflict):
		return ErrConflict
	case errors.Is(err, distribution.ErrRule):
		return ErrInput
	default:
		return err
	}
}

func (s *Store) finishForwardGuard(p Principal, lease Lease, kind string, wait time.Duration) func(context.Context, *database.TenantTx) error {
	return func(ctx context.Context, tx *database.TenantTx) error {
		h, err := s.lockDevice(ctx, tx, p)
		if err != nil {
			return err
		}
		if !matchesForward(h, lease) || h.forwardKind != kind {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE edge_relay_devices SET holder='',fence='',current_job='',lease_until=0,forward_kind='',forward_plan=NULL,next_ms=?
 WHERE tenant_id=? AND id=? AND generation=? AND current_job=?`, max(h.next, h.now+wait.Milliseconds()), p.Tenant, p.ID, p.Generation, lease.Job)
		return err
	}
}

func (s *Store) releaseForward(ctx context.Context, p Principal, lease Lease) error {
	c := p.ctx(ctx)
	return s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, err := s.lockDevice(c, tx, p)
		if err != nil {
			return err
		}
		if !matchesForward(h, lease) || h.forwardKind == "" {
			return nil
		}
		return s.finishForwardGuard(p, lease, h.forwardKind, 0)(c, tx)
	})
}
