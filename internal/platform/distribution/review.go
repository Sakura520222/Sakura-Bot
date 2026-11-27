// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const reviewWaiting = "awaiting_review"
const reviewPageSize = 25

type ReviewMessage struct {
	SourceID int64  `json:"source_message_id"`
	TargetID int64  `json:"target_message_id,omitempty"`
	Text     string `json:"text"`
	Kind     string `json:"kind"`
	Link     string `json:"source_link,omitempty"`
}

type DeliveryReview struct {
	ID          string          `json:"id"`
	RuleID      string          `json:"rule_id"`
	TargetAsset string          `json:"target_asset"`
	Mode        string          `json:"mode"`
	CreatedAt   int64           `json:"created_at_ms"`
	Items       []ReviewMessage `json:"items"`
}

type ReviewPage struct {
	Items      []DeliveryReview `json:"items"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

func (r Rule) RequiresReview() bool {
	return r.Filters != nil && r.Filters.RequireReview
}

func (b Batch) needsReview() bool {
	return b.Rule.RequiresReview() && len(b.Items) != 0 && !b.Items[0].Deleted
}

// MatchesReviewedSource compares a fresh native read with its queued source.
func (m Mapping) MatchesReviewedSource(observed Content) bool {
	// A queued Bot API file reference and an MTProto snapshot can represent
	// the same media. Compare the normalized payload as well as its version.
	return observed.ID == m.SourceID && observed.Changed == m.Changed &&
		m.Desired.Forwarded == observed.Forwarded && m.Desired.ReplyTo == observed.ReplyTo &&
		TargetContentConflict(m.Desired, observed) == ""
}

func deliveryReviewHash(b Batch) (string, error) {
	type item struct {
		ID, SourceHash, PreparedHash, File, Asset string
		Source, Target, Changed, Bot              int64
	}
	p := struct {
		Rule                string
		Revision, ReplyTo   int64
		Source, Destination int64
		Publish             bool
		Items               []item
	}{b.Rule.ID, b.Rule.Revision, b.ReplyTarget, b.Rule.SourceChat, b.Rule.TargetChat, b.Publish, make([]item, 0, len(b.Items))}
	for _, m := range b.Items {
		p.Items = append(p.Items, item{m.ID, m.SourceHash, m.Desired.sourceHash(), m.Desired.Media.File, m.MediaAsset,
			m.SourceID, m.TargetID, m.Changed, m.Bot})
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// PrepareReview lets a worker park a fully prepared delivery before reserving
// Telegram send capacity. Dispatch also enforces this gate for all callers.
func (s *Store) PrepareReview(ctx context.Context, b Batch) (bool, error) {
	if !b.needsReview() {
		return true, nil
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: b.Rule.Tenant, CommunityID: b.Rule.Community})
	var ready bool
	err := s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		valid, err := s.validateBatch(ctx, tx, b, "working")
		if err != nil || !valid {
			return err
		}
		ready, err = s.reviewGate(ctx, tx, b)
		return err
	})
	return ready, err
}

func (s *Store) reviewGate(ctx context.Context, tx *database.TenantTx, b Batch) (bool, error) {
	hash, err := deliveryReviewHash(b)
	if err != nil {
		return false, err
	}
	r := b.Rule
	bound := b.Items[0].ReviewID
	for _, m := range b.Items {
		if m.ReviewID != bound {
			bound = ""
			break
		}
	}
	if bound != "" {
		var state, saved string
		row, err := tx.QueryRowContext(ctx, `SELECT state,delivery_hash FROM forward_delivery_reviews
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND id=? AND rule_revision=?`,
			r.Tenant, r.Community, r.ID, bound, r.Revision)
		if err != nil {
			return false, err
		}
		err = row.Scan(&state, &saved)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if saved == hash && state == "approved" {
			return true, nil
		}
		if saved == hash && state == "rejected" {
			_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='rejected',reason_code='review_rejected',lease_id='',media_asset=''
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND lease_id=? AND sync_status='working'`,
				r.Tenant, r.Community, r.ID, b.Lease)
			return false, err
		}
	}
	items := make([]ReviewMessage, 0, len(b.Items))
	for _, m := range b.Items {
		items = append(items, ReviewMessage{SourceID: m.SourceID, TargetID: m.TargetID, Text: m.Desired.Text,
			Kind: m.Desired.Kind, Link: sourcePostLink(r, m.SourceID)})
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return false, err
	}
	id := database.NewUUIDv7Hex()
	now := s.now().UnixMilli()
	_, err = tx.ExecContext(ctx, `INSERT INTO forward_delivery_reviews
 (id,tenant_id,community_id,rule_id,rule_revision,delivery_hash,state,item_count,preview_json,created_at)
 VALUES(?,?,?,?,?,?,'pending',?,?,?)`, id, r.Tenant, r.Community, r.ID, r.Revision, hash, len(items), string(raw), now)
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE forward_message_mappings SET
 sync_status='awaiting_review',reason_code='',review_id=?,lease_id='',updated_at=?
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND lease_id=? AND sync_status='working'`,
		id, now, r.Tenant, r.Community, r.ID, b.Lease)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err == nil && n != int64(len(items)) {
		err = ErrConflict
	}
	return false, err
}

func (s *Store) ReviewQueue(ctx context.Context, community, after string) (ReviewPage, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return ReviewPage{}, err
	}
	if after != "" && !validReviewID(after) {
		return ReviewPage{}, ErrRule
	}
	rows, err := s.scoped.QueryContext(ctx, `SELECT q.id,q.rule_id,r.target_asset,r.mode,q.created_at,q.preview_json
 FROM forward_delivery_reviews q JOIN forwarding_rules r ON r.tenant_id=q.tenant_id AND r.community_id=q.community_id AND r.id=q.rule_id
 WHERE q.tenant_id=? AND q.community_id=? AND q.state='pending' AND q.rule_revision=r.revision AND r.enabled=TRUE AND q.id>?
 AND q.item_count=(SELECT COUNT(*) FROM forward_message_mappings m
  WHERE m.tenant_id=q.tenant_id AND m.community_id=q.community_id AND m.rule_id=q.rule_id AND m.review_id=q.id AND m.sync_status='awaiting_review')
 ORDER BY q.id LIMIT ?`, tid, community, after, reviewPageSize+1)
	if err != nil {
		return ReviewPage{}, err
	}
	defer rows.Close()
	out := ReviewPage{Items: []DeliveryReview{}}
	for rows.Next() {
		if len(out.Items) == reviewPageSize {
			out.NextCursor = out.Items[len(out.Items)-1].ID
			break
		}
		var item DeliveryReview
		var raw string
		if err := rows.Scan(&item.ID, &item.RuleID, &item.TargetAsset, &item.Mode, &item.CreatedAt, &raw); err != nil {
			return ReviewPage{}, err
		}
		if err := json.Unmarshal([]byte(raw), &item.Items); err != nil {
			return ReviewPage{}, err
		}
		out.Items = append(out.Items, item)
	}
	return out, rows.Err()
}

func validReviewID(id string) bool {
	if len(id) != 32 {
		return false
	}
	var decoded [16]byte
	_, err := hex.Decode(decoded[:], []byte(id))
	return err == nil
}

func (s *Store) DecideReview(ctx context.Context, community, id, decision string) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	if !validReviewID(id) || tc.ActorID == "" || (decision != "approve" && decision != "reject") {
		return ErrRule
	}
	row, err := s.scoped.QueryRowContext(ctx, `SELECT rule_id FROM forward_delivery_reviews
 WHERE tenant_id=? AND community_id=? AND id=?`, tc.TenantID, community, id)
	if err != nil {
		return err
	}
	var ruleID string
	if err := row.Scan(&ruleID); errors.Is(err, sql.ErrNoRows) {
		return ErrMissing
	} else if err != nil {
		return err
	}
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		r, err := s.locked(ctx, tx, community, ruleID)
		if err != nil {
			return err
		}
		if !r.Enabled || !r.RequiresReview() {
			return ErrConflict
		}
		row, err := tx.QueryRowContext(ctx, `SELECT state,item_count,rule_revision FROM forward_delivery_reviews
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND id=?`+s.lockSuffix(), tc.TenantID, community, ruleID, id)
		if err != nil {
			return err
		}
		var state string
		var count, revision int64
		if err = row.Scan(&state, &count, &revision); errors.Is(err, sql.ErrNoRows) {
			return ErrMissing
		} else if err != nil {
			return err
		}
		if state != "pending" || revision != r.Revision {
			return ErrConflict
		}
		resultState, next, reason := "approved", "pending", ""
		if decision == "reject" {
			resultState, next, reason = "rejected", "rejected", "review_rejected"
		}
		now := s.now().UnixMilli()
		res, err := tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status=?,reason_code=?,due_at=0,
 lease_id='',updated_at=?,media_asset=CASE WHEN ? THEN '' ELSE media_asset END
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND review_id=? AND sync_status='awaiting_review'`,
			next, reason, now, decision == "reject", tc.TenantID, community, ruleID, id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n != count || n == 0 {
			if err != nil {
				return err
			}
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE forward_delivery_reviews SET state=?,preview_json='',reviewer_id=?,decided_at=?
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND id=? AND state='pending'`,
			resultState, tc.ActorID, now, tc.TenantID, community, ruleID, id)
		return err
	})
}

// invalidateReviews releases the other members of an interrupted album as
// well as retiring its draft. A rule edit can invalidate all its drafts.
func (s *Store) invalidateReviews(ctx context.Context, tx *database.TenantTx, r Rule, id string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE forward_delivery_reviews SET state='obsolete',preview_json='',decided_at=?
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND state='pending' AND (?='' OR id=?)`,
		s.now().UnixMilli(), r.Tenant, r.Community, r.ID, id, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='pending',reason_code='',
 review_id='',lease_id='',due_at=0 WHERE tenant_id=? AND community_id=? AND rule_id=? AND sync_status='awaiting_review'
 AND (?='' OR review_id=?)`, r.Tenant, r.Community, r.ID, id, id)
	return err
}

func (s *Store) invalidateAlbumReview(ctx context.Context, tx *database.TenantTx, r Rule, album string) error {
	row, err := tx.QueryRowContext(ctx, `SELECT review_id FROM forward_message_mappings
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND source_grouped_id=? AND target_message_id=0
 AND sync_status='awaiting_review' AND review_id<>'' LIMIT 1`, r.Tenant, r.Community, r.ID, album)
	if err != nil {
		return err
	}
	var id string
	if err := row.Scan(&id); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if id != "" {
		if err := s.invalidateReviews(ctx, tx, r, id); err != nil {
			return err
		}
	}
	// Rejection applies to the previous batch. A changed album returns to
	// review as a whole while its earlier rejection remains in the audit.
	_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='pending',reason_code='',review_id='',due_at=0
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND source_grouped_id=? AND target_message_id=0
 AND source_deleted=FALSE AND sync_status='rejected' AND reason_code='review_rejected'`,
		r.Tenant, r.Community, r.ID, album)
	return err
}
