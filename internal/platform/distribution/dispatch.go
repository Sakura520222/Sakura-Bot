// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"time"
)

type Outcome struct {
	Status, Code string
	IDs          []int64
	Applied      []Content
	Delay        time.Duration
	CountFailure bool
}
type Deliver func(context.Context, Batch) Outcome

func (s *Store) validateBatch(ctx context.Context, tx *database.TenantTx, b Batch, want string) (bool, error) {
	r, err := s.lockedForDelivery(ctx, tx, b.Rule.Community, b.Rule.ID)
	if errors.Is(err, ErrMissing) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	stale := !r.Enabled || r.Revision != b.Rule.Revision
	if !stale && b.Publish {
		paging, err := s.reconciliationPaging(ctx, tx, r, b.Items[0].Bot)
		if err != nil {
			return false, err
		}
		stale = paging
	}
	// An album can gain members after any publisher claims it. Rebuild the
	// batch before transport if the claim no longer represents the whole album.
	if !stale && b.Publish && b.Items[0].Album != "" {
		first := b.Items[0]
		row, err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM forward_message_mappings
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND source_grouped_id=? AND bot_id=? AND source_deleted=FALSE`,
			r.Tenant, r.Community, r.ID, first.Album, first.Bot)
		if err != nil {
			return false, err
		}
		var count int
		if err := row.Scan(&count); err != nil {
			return false, err
		}
		stale = count != len(b.Items)
	}
	for _, before := range b.Items {
		row, err := tx.QueryRowContext(ctx, "SELECT "+mapFields+" FROM forward_message_mappings WHERE tenant_id=? AND rule_id=? AND source_message_id=?"+s.lockSuffix(), r.Tenant, r.ID, before.SourceID)
		if err != nil {
			return false, err
		}
		m, err := scanMap(row)
		if err != nil {
			return false, err
		}
		if m.Status != want || m.Lease != b.Lease {
			return false, nil
		}
		if m.Update != before.Update || m.Changed != before.Changed || m.SourcePTS != before.SourcePTS || m.MutationSeq != before.MutationSeq ||
			m.Album != before.Album ||
			m.SourceHash != before.SourceHash || m.ReviewID != before.ReviewID || m.Deleted != before.Deleted ||
			m.MediaPending || m.MediaAsset != before.MediaAsset {
			stale = true
		}
	}
	if stale {
		next := "pending"
		if !r.Enabled {
			next = "paused"
		}
		_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status=?,reason_code='',due_at=0,lease_id='' WHERE tenant_id=? AND rule_id=? AND lease_id=? AND sync_status=?`, next, r.Tenant, r.ID, b.Lease, want)
		return false, err
	}
	return true, nil
}

// RenewMediaPreparation keeps the working lease alive while the source file
// moves through MTProto. The send fence is acquired only after preparation.
func (s *Store) RenewMediaPreparation(ctx context.Context, b Batch) (bool, error) {
	if !b.UsesOriginalMediaRelay() {
		return false, ErrRule
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: b.Rule.Tenant, CommunityID: b.Rule.Community})
	var valid bool
	err := s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		var err error
		valid, err = s.validateBatch(ctx, tx, b, "working")
		if err != nil || !valid {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET due_at=?
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND lease_id=? AND sync_status='working'`,
			s.now().Add(4*time.Minute).UnixMilli(), b.Rule.Tenant, b.Rule.Community, b.Rule.ID, b.Lease)
		return err
	})
	return valid, err
}

func (s *Store) Dispatch(ctx context.Context, b Batch, pre Outcome, deliver Deliver) error {
	if b.Publish && b.Rule.ExternalNative() {
		return ErrRule
	}
	return s.dispatch(ctx, b, pre, nil, deliver)
}

func (s *Store) DispatchNative(ctx context.Context, b Batch, pre Outcome, guard func(context.Context, *database.TenantTx) error, deliver Deliver) error {
	if !b.Publish || !b.Rule.ExternalNative() || guard == nil {
		return ErrRule
	}
	return s.dispatch(ctx, b, pre, guard, deliver)
}

// dispatch commits a durable send fence before a non-idempotent Telegram
// operation. Bindings, rule, mapping and any collector lease are checked again
// before transport.
func (s *Store) dispatch(ctx context.Context, b Batch, pre Outcome, guard func(context.Context, *database.TenantTx) error, deliver Deliver) error {
	if len(b.Items) == 0 {
		return ErrRule
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: b.Rule.Tenant, CommunityID: b.Rule.Community})
	want := "working"
	needsFence := b.Publish || b.Rule.ExternalNative() && b.Items[0].Deleted && b.Items[0].TargetID > 0 && b.Rule.Delete == "mark"
	if pre.Status == "" && (needsFence || b.needsReview()) {
		var ready bool
		err := s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
			valid, err := s.validateBatch(ctx, tx, b, want)
			if err != nil || !valid {
				return err
			}
			if guard != nil {
				if err = guard(ctx, tx); err != nil {
					return err
				}
			}
			if b.needsReview() {
				approved, err := s.reviewGate(ctx, tx, b)
				if err != nil || !approved {
					return err
				}
			}
			if needsFence {
				_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='sending',due_at=? WHERE tenant_id=? AND rule_id=? AND lease_id=? AND sync_status='working'`, s.now().Add(time.Minute).UnixMilli(), b.Rule.Tenant, b.Rule.ID, b.Lease)
			}
			ready = err == nil
			return err
		})
		if err != nil || !ready {
			return err
		}
		if needsFence {
			want = "sending"
		}
	}
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		valid, err := s.validateBatch(ctx, tx, b, want)
		if err != nil || !valid {
			return err
		}
		if guard != nil {
			if err = guard(ctx, tx); err != nil {
				return err
			}
		}
		o := pre
		if b.Rule.External != nil && !b.Items[0].Deleted && o.Status == "" {
			allowed, err := s.externalCollector(ctx, tx, b.Rule.Tenant, b.Rule.External, "")
			if err != nil {
				return err
			}
			if !allowed {
				o = Outcome{Status: "blocked", Code: "source_account_inactive"}
				if b.Rule.External.UserBot == OriginalUserBotID {
					o = Outcome{Status: "pending", Code: "source_account_offline", Delay: 3 * time.Second}
				}
			}
		}
		if b.Rule.Mode == "smart" && !b.Items[0].Deleted && o.Status == "" {
			if err := s.smartAuthorized(ctx, tx, b.Rule); errors.Is(err, ErrSmartConsent) {
				o = Outcome{Status: "blocked", Code: "smart_authorization"}
			} else if err != nil {
				return err
			}
		}
		if o.Status == "" {
			o = deliver(ctx, b)
		}
		if o.Code == "protected_content" && b.Rule.Mode == "smart" {
			for _, m := range b.Items {
				if _, err = tx.ExecContext(ctx, `UPDATE forward_smart_versions SET state='withdrawn',output_text='' WHERE tenant_id=? AND rule_id=? AND mapping_id=?`, b.Rule.Tenant, b.Rule.ID, m.ID); err != nil {
					return err
				}
			}
		}
		if o.Status == "sent" && b.Publish {
			seen := map[int64]bool{}
			ok := len(o.IDs) == len(b.Items)
			for _, id := range o.IDs {
				if id <= 0 || seen[id] {
					ok = false
				}
				seen[id] = true
			}
			if !ok {
				o = Outcome{Status: "unknown", Code: "partial_or_missing_receipt"}
			}
		}
		for j, m := range b.Items {
			state, reason := o.Status, o.Code
			attempts := m.Attempts
			if o.CountFailure {
				attempts++
			}
			if state == "pending" && attempts >= 8 {
				state = "failed"
				reason = "retry_exhausted"
			}
			target := m.TargetID
			if b.Publish && state == "sent" {
				target = o.IDs[j]
			}
			applied := m.Applied
			if state == "sent" {
				applied = m.Desired
			}
			if len(o.Applied) == len(b.Items) {
				applied = o.Applied[j]
			}
			if state == "sent" {
				applied.FooterAnchor = m.Desired.FooterAnchor || m.Applied.FooterAnchor
			}
			raw := ""
			hash := ""
			if applied.Kind != "" && state != "removed" {
				buf, err := json.Marshal(applied)
				if err != nil {
					return err
				}
				raw = string(buf)
				hash = applied.hash()
			}
			clearDesired := state == "sent" || state == "marked" || state == "removed" || state == "retained" || state == "unknown" || reason == "protected_content"
			releaseMedia := clearDesired || state == "conflict" || reason == "external_media_unsupported" || reason == "external_media_too_large"
			if m.Deleted && (state == "marked" || state == "removed" || state == "retained") {
				raw = ""
			}
			now := s.now()
			appliedAt := m.AppliedAt
			if state == "sent" || state == "marked" || state == "removed" {
				appliedAt = now.UnixMilli()
			}
			_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET target_message_id=?,sync_status=?,reason_code=?,attempts=?,due_at=?,updated_at=?,lease_id='',applied_json=?,applied_hash=?,target_applied_at=?,
 desired_json=CASE WHEN ? THEN '' ELSE desired_json END,media_asset=CASE WHEN ? THEN '' ELSE media_asset END
 WHERE tenant_id=? AND rule_id=? AND id=? AND lease_id=?`,
				target, state, reason, attempts, now.Add(o.Delay).UnixMilli(), now.UnixMilli(), raw, hash, appliedAt, clearDesired, releaseMedia, b.Rule.Tenant, b.Rule.ID, m.ID, b.Lease)
			if err != nil {
				return err
			}
		}
		return nil
	})
}
