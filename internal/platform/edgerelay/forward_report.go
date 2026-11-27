// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgerelay

import (
	"context"
	"math"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
)

const MaxForwardPage = 8 << 20
const maxForwardWaitSeconds = 365 * 86400

type ForwardReport struct {
	Lease
	Result    *distribution.ReconciliationResult `json:"result,omitempty"`
	SourcePTS []int64                            `json:"source_pts,omitempty"`
	Fault     string                             `json:"fault,omitempty"`
	Wait      int64                              `json:"wait_seconds,omitempty"`
}

func (s *Store) ReportForward(ctx context.Context, p Principal, report ForwardReport, dist *distribution.Store) error {
	c := p.ctx(ctx)
	if err := s.available(c, p.Tenant); err != nil {
		return err
	}
	plan, err := s.readForward(c, p, report.Lease)
	if err != nil {
		return err
	}
	if report.Fault != "" {
		if report.Result != nil || len(report.SourcePTS) != 0 {
			return ErrInput
		}
		return s.failForward(c, p, plan, report.Fault, report.Wait, dist)
	}
	if plan.Source == nil || report.Wait != 0 || report.Result == nil {
		return ErrInput
	}
	w, err := dist.ResumeEdgeSource(c, p.ID, *plan.Source)
	if err != nil {
		_ = s.releaseForward(c, p, report.Lease)
		return edgeWorkError(err)
	}
	result, err := validateForwardReport(report, plan.Work, time.Now().Unix())
	if err != nil {
		return err
	}
	err = dist.FinishCollected(c, w, result, s.finishForwardGuard(p, report.Lease, forwardSource, 0))
	if err == nil {
		// A route or reconciler lease may have changed after ResumeEdgeSource.
		// Release the same slot even if the reconciler discarded that result.
		_ = s.releaseForward(c, p, report.Lease)
	}
	return edgeWorkError(err)
}

func validateForwardReport(report ForwardReport, work ForwardWork, now int64) (distribution.ReconciliationResult, error) {
	result := *report.Result
	if result.PTS < 0 || result.PTS > math.MaxInt32 || len(result.Changes) != len(report.SourcePTS) || len(result.Changes) > 4096 ||
		result.Delay < 0 || result.Earliest < 0 || result.Delay > 24*time.Hour || result.Earliest > 24*time.Hour {
		return result, ErrInput
	}
	switch result.State {
	case distribution.ReconciliationCurrent, distribution.ReconciliationPaging, distribution.ReconciliationGap:
		if result.Anchor != nil || result.Backfill != nil || work.Backfill.PTS != 0 {
			return result, ErrInput
		}
	case distribution.ReconciliationBackfill:
		if work.Backfill.PTS != 0 {
			if result.Anchor != nil || result.Backfill == nil || !slices.Equal(work.IDs, result.Backfill.IDs) {
				return result, ErrInput
			}
		} else if result.Anchor == nil || result.Backfill != nil || len(result.Changes) != 0 {
			return result, ErrInput
		}
	default:
		return result, ErrInput
	}
	seen := make(map[int64]bool, len(result.Changes))
	for i := range result.Changes {
		change := &result.Changes[i]
		c := &change.Content
		c.SourcePTS = report.SourcePTS[i]
		if c.ID <= 0 || c.ID > math.MaxInt32 || seen[c.ID] || c.SourcePTS < 0 || c.SourcePTS > math.MaxInt32 ||
			c.Media.File != "" || c.Media.Origin != "" || c.Forward != nil || change.Deleted && change.Unreadable {
			return result, ErrInput
		}
		seen[c.ID] = true
		if change.Deleted || change.Unreadable || c.Protected {
			if c.Text != "" || len(c.Entities) != 0 || c.Media.Unique != "" || c.Kind != "" {
				return result, ErrInput
			}
			continue
		}
		if !edgeContentValid(*c, now) {
			return result, ErrInput
		}
	}
	// Keep Telegram's retry floor. The normal reader supplies the fallback
	// interval when it has no live socket subscription.
	result.Delay = max(result.Delay, result.Earliest)
	if result.State == distribution.ReconciliationCurrent {
		result.Delay = max(result.Delay, time.Second)
	}
	return result, nil
}

func edgeContentValid(c distribution.Content, now int64) bool {
	if c.Published <= 0 || c.Published > now+300 || c.Changed < c.Published || c.Changed > now+300 ||
		c.ReplyTo < 0 || c.ReplyTo > math.MaxInt32 || c.Media.Size < 0 || len(c.Album) > 96 || len(c.Media.Unique) > 160 ||
		len(c.Text) > 16<<10 || !utf8.ValidString(c.Text) || !distribution.ValidTextEntities(c.Text, c.Entities) ||
		c.Kind != "text" && c.Kind != "poll" && distribution.ExternalMediaLimit(c.Kind) == 0 ||
		c.Kind == "text" && c.Text == "" {
		return false
	}
	for _, ent := range c.Entities {
		if len(ent.URL) > 2048 || len(ent.Language) > 64 || len(ent.CustomEmojiID) > 64 {
			return false
		}
	}
	return true
}

func (s *Store) failForward(ctx context.Context, p Principal, plan *forwardPlan, fault string, seconds int64, dist *distribution.Store) error {
	delay := 30 * time.Second
	var wait time.Duration
	switch fault {
	case "unavailable", "changed":
	case "access_denied", "session_expired", "local_not_allowed", "too_large":
		delay = 5 * time.Minute
	case "missing":
	case "flood_wait":
		if seconds < 1 {
			return ErrInput
		}
		wait = time.Duration(min(seconds, int64(maxForwardWaitSeconds))) * time.Second
		delay = wait
	default:
		return ErrInput
	}
	finish := s.finishForwardGuard(p, plan.Work.Lease, plan.Work.Kind, wait)
	if plan.Source != nil {
		w, err := dist.ResumeEdgeSource(ctx, p.ID, *plan.Source)
		if err != nil {
			return edgeWorkError(err)
		}
		state := distribution.ReconciliationUnavailable
		if fault == "access_denied" {
			state = distribution.ReconciliationProtected
		}
		return edgeWorkError(dist.FinishCollected(ctx, w, distribution.ReconciliationResult{State: state, Delay: delay, Earliest: delay}, finish))
	}
	if plan.Media != nil {
		w, err := dist.ResumeEdgeMedia(ctx, p.ID, *plan.Media)
		if err != nil {
			return edgeWorkError(err)
		}
		out := distribution.Outcome{Status: "pending", Code: "external_media_waiting", Delay: delay, CountFailure: fault != "flood_wait"}
		switch fault {
		case "access_denied":
			out = distribution.Outcome{Status: "blocked", Code: "protected_content"}
		case "local_not_allowed", "session_expired":
			out = distribution.Outcome{Status: "failed", Code: "source_account_inactive"}
		case "missing":
			out = distribution.Outcome{Status: "conflict", Code: distribution.SourceHistoryUnavailable}
		case "too_large":
			out = distribution.Outcome{Status: "blocked", Code: "external_media_too_large"}
		}
		return edgeWorkError(dist.FinishExternalMedia(ctx, w, "", out, finish))
	}
	return ErrInput
}
