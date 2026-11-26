// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/gotd/td/tgerr"
)

type channelChangesReader interface {
	SelfID() int64
	IsConnected() bool
	FetchChannelChanges(context.Context, int64, string, int64) (mtproto.ChannelChanges, error)
	FetchChannelSnapshot(context.Context, int64, string, []int64) (mtproto.ChannelSnapshot, error)
}

// The reader is the existing main Bot client in native or RPC-only mode.
func (r *Runtime) RunDistributionReconciliation(ctx context.Context, reader channelChangesReader) error {
	if r.distribution == nil {
		return nil
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		delay, err := r.reconcileDistribution(ctx, reader, distribution.ReconcileEither)
		if err != nil && ctx.Err() == nil {
			r.logger.Warn("保存频道分发增量核对结果失败")
		}
		timer.Reset(delay)
	}
}

func (r *Runtime) reconcileDistribution(ctx context.Context, reader channelChangesReader, side distribution.ReconciliationSide) (time.Duration, error) {
	const idle = 10 * time.Second
	if r.botID <= 0 || !reader.IsConnected() || reader.SelfID() != r.botID {
		return idle, nil
	}
	claim, err := r.distribution.ClaimReconciliation(ctx, r.botID, side)
	if err != nil || claim == nil {
		return idle, err
	}
	work, cancel := context.WithTimeout(ctx, 25*time.Second)
	channel := claim.Rule.SourceChat
	var name string
	if claim.Side == distribution.ReconcileTarget {
		channel = claim.Rule.TargetChat
		member, memberErr := r.api.GetChatMember(work, r.token, channel, r.botID)
		switch {
		case memberErr != nil:
			err = memberErr
		case !channelAdmin(member, r.botID, false):
			err = ErrDistributionRights
		default:
			name, err = r.targetChannelName(work, channel)
		}
	} else {
		name, err = r.checkDistributionAccess(work, channel, claim.Rule.TargetChat, false)
	}
	var result distribution.ReconciliationResult
	if err == nil {
		if claim.Backfill.PTS > 0 {
			result, err = r.readBackfillPage(work, reader, channel, name, *claim)
		} else {
			var delta mtproto.ChannelChanges
			delta, err = reader.FetchChannelChanges(work, channel, name, claim.PTS)
			if err == nil {
				result = reconciliationDelta(delta)
			}
		}
	}
	cancel()
	next := time.Second
	if err != nil {
		result.State, result.Delay = distribution.ReconciliationUnavailable, time.Minute
		if errors.Is(err, ErrProtectedChannel) {
			result.State, result.Delay = distribution.ReconciliationProtected, 5*time.Minute
		}
		if wait, ok := tgerr.AsFloodWait(err); ok {
			next = max(next, wait)
		} else if out := distributionRightsOutcome(err, 0); out.Code == "telegram_429" {
			next = max(next, out.Delay)
		}
		result.Delay = max(result.Delay, next)
		result.Earliest = next
	}
	finish, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	return next, r.distribution.FinishReconciliation(finish, *claim, result)
}

func reconciliationDelta(delta mtproto.ChannelChanges) distribution.ReconciliationResult {
	result := distribution.ReconciliationResult{
		State: distribution.ReconciliationCurrent,
		PTS:   delta.PTS, Delay: max(5*time.Minute, delta.RetryAfter), Earliest: delta.RetryAfter,
	}
	switch {
	case delta.GapAnchor != nil:
		result.State, result.Delay, result.Anchor = distribution.ReconciliationBackfill, max(time.Second, delta.RetryAfter), delta.GapAnchor
		return result
	case delta.HistoryGap:
		result.State, result.Delay = distribution.ReconciliationGap, max(30*time.Minute, delta.RetryAfter)
	case !delta.Final:
		result.State, result.Delay = distribution.ReconciliationPaging, max(time.Second, delta.RetryAfter)
	}
	result.Changes = reconciliationMessages(delta.Messages, delta.SnapshotPTS)
	for _, id := range delta.Deleted {
		result.Changes = append(result.Changes, distribution.ReconciliationChange{Content: distribution.Content{ID: int64(id)}, Deleted: true})
	}
	return result
}

func (r *Runtime) readBackfillPage(ctx context.Context, reader channelChangesReader, channel int64, name string, claim distribution.ReconciliationWork) (distribution.ReconciliationResult, error) {
	ids, err := r.distribution.BackfillIDs(ctx, claim)
	if err != nil {
		return distribution.ReconciliationResult{}, err
	}
	result := distribution.ReconciliationResult{
		State: distribution.ReconciliationBackfill, Delay: time.Second, Backfill: &distribution.BackfillPage{IDs: ids},
	}
	if len(ids) == 0 {
		return result, nil
	}
	snapshot, err := reader.FetchChannelSnapshot(ctx, channel, name, ids)
	if err != nil {
		return distribution.ReconciliationResult{}, err
	}
	if snapshot.PTS < claim.Backfill.PTS {
		return distribution.ReconciliationResult{}, errors.New("Telegram snapshot predates the history anchor")
	}
	result.Backfill.SnapshotPTS = snapshot.PTS
	result.Changes = reconciliationMessages(snapshot.Messages, snapshot.PTS)
	for _, id := range snapshot.Missing {
		result.Changes = append(result.Changes, distribution.ReconciliationChange{Content: distribution.Content{ID: id}, Unreadable: true})
	}
	return result, nil
}

func reconciliationMessages(messages []*mtproto.IncomingMessage, pts int64) []distribution.ReconciliationChange {
	var changes []distribution.ReconciliationChange
	for _, message := range messages {
		if message == nil {
			continue
		}
		if content, ok := distribution.FromMTProto(message, message.EditDate != nil); ok {
			content.SourcePTS = pts
			changes = append(changes, distribution.ReconciliationChange{Content: content})
		}
	}
	return changes
}
