// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgerelay

import (
	"context"
	"errors"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
)

const ForwardFileNameLimit = 512

type ForwardUpload struct {
	lease Lease
	work  distribution.ExternalMediaWork
}

func (u ForwardUpload) Limit() int64 {
	return distribution.ExternalMediaLimit(u.work.Mapping.Desired.Kind)
}

// BeginForwardFile checks and reserves the active media slot before the HTTP
// layer starts reading the bounded binary body.
func (s *Store) BeginForwardFile(ctx context.Context, p Principal, job string, dist *distribution.Store) (ForwardUpload, error) {
	if !ID.MatchString(job) {
		return ForwardUpload{}, ErrInput
	}
	c := p.ctx(ctx)
	if err := s.available(c, p.Tenant); err != nil {
		return ForwardUpload{}, err
	}
	var plan *forwardPlan
	err := s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, err := s.lockDevice(c, tx, p)
		if err != nil {
			return err
		}
		if h.job != job || h.until <= h.now || h.forwardKind != forwardMedia {
			return ErrConflict
		}
		plan, err = s.forwardPlan(c, tx, p, h)
		if err != nil {
			return err
		}
		if plan.Media == nil || distribution.ExternalMediaLimit(plan.Media.Kind) == 0 {
			return ErrConflict
		}
		_, err = tx.ExecContext(c, `UPDATE edge_relay_devices SET forward_kind=?,lease_until=?
 WHERE tenant_id=? AND id=? AND generation=? AND current_job=?`, forwardUploading, h.now+forwardLeaseTTL.Milliseconds(), p.Tenant, p.ID, p.Generation, job)
		return err
	})
	if err != nil {
		return ForwardUpload{}, err
	}
	w, err := dist.ResumeEdgeMedia(c, p.ID, *plan.Media)
	if err != nil {
		_ = s.releaseForward(c, p, plan.Work.Lease)
		return ForwardUpload{}, edgeWorkError(err)
	}
	return ForwardUpload{lease: plan.Work.Lease, work: w}, nil
}

func (s *Store) AbortForwardFile(ctx context.Context, p Principal, upload ForwardUpload) {
	c := p.ctx(ctx)
	_ = s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, err := s.lockDevice(c, tx, p)
		if err != nil || !matchesForward(h, upload.lease) || h.forwardKind != forwardUploading {
			return err
		}
		_, err = tx.ExecContext(c, `UPDATE edge_relay_devices SET forward_kind=?
 WHERE tenant_id=? AND id=? AND generation=? AND current_job=?`, forwardMedia, p.Tenant, p.ID, p.Generation, upload.lease.Job)
		return err
	})
}

func (s *Store) FinishForwardFile(ctx context.Context, p Principal, upload ForwardUpload, name string, data []byte, dist *distribution.Store, media *mediaassets.Store) error {
	if media == nil || len(data) == 0 || int64(len(data)) > upload.Limit() || len(name) == 0 || len(name) > ForwardFileNameLimit {
		return ErrInput
	}
	c := p.ctx(ctx)
	if err := s.available(c, p.Tenant); err != nil {
		return err
	}
	if err := s.db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
		h, err := s.lockDevice(c, tx, p)
		if err != nil {
			return err
		}
		if !matchesForward(h, upload.lease) || h.forwardKind != forwardUploading {
			return ErrConflict
		}
		return nil
	}); err != nil {
		return err
	}
	w, err := dist.ResumeEdgeMedia(c, p.ID, upload.work.EdgeCheckpoint())
	if err != nil {
		return edgeWorkError(err)
	}
	finish := s.finishForwardGuard(p, upload.lease, forwardUploading, 0)
	asset, err := media.StageForwarding(c, w.Rule.Community, name, data)
	if errors.Is(err, billing.ErrEntitlementExceeded) || errors.Is(err, billing.ErrSubscriptionReadOnly) {
		out := distribution.Outcome{Status: "failed", Code: "external_media_quota"}
		return edgeWorkError(dist.FinishExternalMedia(c, w, "", out, finish))
	}
	if err != nil {
		return err
	}
	attached := false
	err = dist.FinishExternalMedia(c, w, asset.ID, distribution.Outcome{}, func(ctx context.Context, tx *database.TenantTx) error {
		if err := finish(ctx, tx); err != nil {
			return err
		}
		if err := media.AttachForwarding(ctx, tx, w.Rule.Community, asset); err != nil {
			return err
		}
		attached = true
		return nil
	})
	if err == nil && !attached {
		return ErrConflict
	}
	return edgeWorkError(err)
}
