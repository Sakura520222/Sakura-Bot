// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package db

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rolegrants"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type SubmissionReviewItem struct {
	ID              int64      `json:"id"`
	Title           string     `json:"title"`
	Content         string     `json:"content"`
	SubmitterName   string     `json:"submitter_name"`
	TargetChannel   string     `json:"target_channel"`
	TargetChatID    int64      `json:"telegram_chat_id,omitempty"`
	Status          string     `json:"status"`
	IsAnonymous     bool       `json:"is_anonymous"`
	SignatureForced bool       `json:"signature_forced"`
	MediaCount      int        `json:"media_count"`
	ReviewRevision  int64      `json:"review_revision"`
	CreatedAt       *time.Time `json:"created_at,omitempty"`
	ReviewedAt      *time.Time `json:"reviewed_at,omitempty"`
}

func reviewItems(fields scannerForReview) (SubmissionReviewItem, error) {
	var item SubmissionReviewItem
	err := fields.Scan(&item.ID, &item.Title, &item.Content, &item.SubmitterName, &item.TargetChannel, &item.TargetChatID,
		&item.Status, &item.IsAnonymous, &item.SignatureForced, &item.MediaCount, &item.ReviewRevision, &item.CreatedAt, &item.ReviewedAt)
	return item, err
}

type scannerForReview interface{ Scan(...any) error }

var (
	ErrSubmissionDenied  = errors.New("community submission review permission required")
	ErrSubmissionMissing = errors.New("submission not found in this community")
	ErrSubmissionInput   = errors.New("invalid submission review request")
	ErrSubmissionTarget  = errors.New("submission target is not an active channel in this community")
)

func (m *Manager) inSubmissionCommunity(ctx context.Context, community string, fn func(*database.TenantTx, tenant.Context) error) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return ErrSubmissionDenied
	}
	grants := rolegrants.New(m.PlatformDB())
	return m.ScopedDB().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		allowed, err := grants.AuthorizeMember(ctx, tx, community, rbac.PermGuardModerate, rolegrants.ContentReview)
		if err != nil {
			return err
		}
		if !allowed {
			return ErrSubmissionDenied
		}
		return fn(tx, tc)
	})
}

func (m *Manager) ListCommunitySubmissions(ctx context.Context, community, status string, limit, offset int) ([]SubmissionReviewItem, int64, error) {
	switch status {
	case "", "pending", "approved", "published", "rejected":
	default:
		return nil, 0, ErrSubmissionInput
	}
	if limit < 1 || limit > 100 || offset < 0 {
		return nil, 0, ErrSubmissionInput
	}
	results := []SubmissionReviewItem{}
	var total int64
	err := m.inSubmissionCommunity(ctx, community, func(tx *database.TenantTx, tc tenant.Context) error {
		count, err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM submissions
			WHERE tenant_id=? AND community_id=? AND (?='' OR status=?)`, tc.TenantID, community, status, status)
		if err != nil {
			return err
		}
		if err = count.Scan(&total); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,COALESCE(NULLIF(ai_optimized_title,''),title),
			LEFT(COALESCE(NULLIF(ai_optimized_content,''),content,''),320),
			COALESCE(submitter_name,''),COALESCE(target_channel,''),COALESCE(telegram_chat_id,0),COALESCE(status,'pending'),
			COALESCE(is_anonymous,FALSE),COALESCE(signature_forced,FALSE),COALESCE(JSON_LENGTH(media_files),0),
			review_revision,created_at,reviewed_at FROM submissions
			WHERE tenant_id=? AND community_id=? AND (?='' OR status=?)
			ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?`, tc.TenantID, community, status, status, limit, offset)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			item, err := reviewItems(rows)
			if err != nil {
				return err
			}
			results = append(results, item)
		}
		return rows.Err()
	})
	return results, total, err
}

func (m *Manager) ReadCommunitySubmissionView(ctx context.Context, community string, id int64) (SubmissionReviewItem, error) {
	var result SubmissionReviewItem
	err := m.inSubmissionCommunity(ctx, community, func(tx *database.TenantTx, tc tenant.Context) error {
		row, err := tx.QueryRowContext(ctx, `SELECT id,COALESCE(NULLIF(ai_optimized_title,''),title),
			COALESCE(NULLIF(ai_optimized_content,''),content,''),
			COALESCE(submitter_name,''),COALESCE(target_channel,''),COALESCE(telegram_chat_id,0),COALESCE(status,'pending'),
			COALESCE(is_anonymous,FALSE),COALESCE(signature_forced,FALSE),COALESCE(JSON_LENGTH(media_files),0),
			review_revision,created_at,reviewed_at FROM submissions
			WHERE tenant_id=? AND community_id=? AND id=?`, tc.TenantID, community, id)
		if err != nil {
			return err
		}
		result, err = reviewItems(row)
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrSubmissionMissing
		}
		return err
	})
	return result, err
}

// ReadCommunitySubmissionMedia loads only one attachment after authorizing
// this community. Queue and detail reads do not transfer base64 attachments.
func (m *Manager) ReadCommunitySubmissionMedia(ctx context.Context, community string, id int64, index int) ([]byte, error) {
	if index < 0 {
		return nil, ErrSubmissionInput
	}
	var raw []byte
	err := m.inSubmissionCommunity(ctx, community, func(tx *database.TenantTx, tc tenant.Context) error {
		row, err := tx.QueryRowContext(ctx, `SELECT JSON_EXTRACT(media_files,?) FROM submissions
			WHERE tenant_id=? AND community_id=? AND id=?`, "$["+strconv.Itoa(index)+"]", tc.TenantID, community, id)
		if err != nil {
			return err
		}
		err = row.Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) || err == nil && len(raw) == 0 {
			return ErrSubmissionMissing
		}
		return err
	})
	return raw, err
}

func readCommunitySubmission(ctx context.Context, tx *database.TenantTx, tid, community string, id int64) (Submission, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+submissionColumnsSQL+` FROM submissions
		WHERE tenant_id=? AND community_id=? AND id=? LIMIT 1`, tid, community, id)
	if err != nil {
		return Submission{}, err
	}
	defer rows.Close()
	results, err := scanSubmissions(rows)
	if err != nil {
		return Submission{}, err
	}
	if len(results) == 0 {
		return Submission{}, ErrSubmissionMissing
	}
	return results[0], nil
}

func submissionTargetAsset(ctx context.Context, tx *database.TenantTx, tid, community string, target int64) (string, error) {
	active, err := tx.QueryRowContext(ctx, `SELECT id FROM managed_chats WHERE tenant_id=? AND community_id=?
		AND telegram_chat_id=? AND chat_type='channel' AND enabled=TRUE FOR SHARE`, tid, community, target)
	if err != nil {
		return "", err
	}
	var asset string
	if err = active.Scan(&asset); errors.Is(err, sql.ErrNoRows) {
		return "", ErrSubmissionTarget
	}
	return asset, err
}

// ReviewCommunitySubmission claims the pending row before any network action.
// A previous Telegram or WebUI decision wins the same status transition.
func (m *Manager) ReviewCommunitySubmission(ctx context.Context, community string, id, revision, target int64, approve, signature bool) (Submission, error) {
	if id < 1 || revision < 1 || approve && target >= 0 || !approve && signature {
		return Submission{}, ErrSubmissionInput
	}
	var result Submission
	err := m.inSubmissionCommunity(ctx, community, func(tx *database.TenantTx, tc tenant.Context) error {
		state := "rejected"
		var asset, chat any
		if approve {
			state = "approved"
			bound, err := submissionTargetAsset(ctx, tx, tc.TenantID, community, target)
			if err != nil {
				return err
			}
			asset, chat = bound, target
		}
		saved, err := tx.ExecContext(ctx, `UPDATE submissions
			SET status=?,reviewed_by_platform_id=?,reviewed_at=?,signature_forced=?,review_revision=review_revision+1,
			managed_chat_id=COALESCE(?,managed_chat_id),telegram_chat_id=COALESCE(?,telegram_chat_id)
			WHERE tenant_id=? AND community_id=? AND id=? AND review_revision=? AND status='pending'`,
			state, tc.ActorID, time.Now().UTC(), signature, asset, chat, tc.TenantID, community, id, revision)
		if err != nil {
			return err
		}
		changes, err := saved.RowsAffected()
		if err != nil {
			return err
		}
		if changes != 1 {
			return ErrSubmissionConflict
		}
		result, err = readCommunitySubmission(ctx, tx, tc.TenantID, community, id)
		if err == nil && signature && (!result.IsAnonymous || result.SubmitterName == "") {
			return ErrSubmissionInput
		}
		return err
	})
	return result, err
}

// ConfirmCommunitySubmissionDelivery rechecks the active grant and target before
// sending the approved revision to Telegram.
func (m *Manager) ConfirmCommunitySubmissionDelivery(ctx context.Context, community string, id, revision, target int64) error {
	return m.inSubmissionCommunity(ctx, community, func(tx *database.TenantTx, tc tenant.Context) error {
		row, err := tx.QueryRowContext(ctx, `SELECT COALESCE(managed_chat_id,'') FROM submissions WHERE tenant_id=? AND community_id=?
			AND id=? AND review_revision=? AND status='approved' AND reviewed_by_platform_id=? AND telegram_chat_id=?`,
			tc.TenantID, community, id, revision, tc.ActorID, target)
		if err != nil {
			return err
		}
		var approvedAsset string
		if err = row.Scan(&approvedAsset); errors.Is(err, sql.ErrNoRows) {
			return ErrSubmissionConflict
		} else if err != nil {
			return err
		}
		asset, err := submissionTargetAsset(ctx, tx, tc.TenantID, community, target)
		if err == nil && asset != approvedAsset {
			return ErrSubmissionTarget
		}
		return err
	})
}

// RecordCommunitySubmissionPublished is a receipt update for an already
// authorized send. It can finish while the HTTP request is being cancelled.
func (m *Manager) RecordCommunitySubmissionPublished(ctx context.Context, community string, id, revision int64) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return ErrSubmissionDenied
	}
	result, err := m.ScopedDB().ExecContext(ctx, `UPDATE submissions SET status='published',review_revision=review_revision+1
		WHERE tenant_id=? AND community_id=? AND id=? AND review_revision=? AND status='approved' AND reviewed_by_platform_id=?`,
		tc.TenantID, community, id, revision, tc.ActorID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrSubmissionConflict
	}
	return err
}
