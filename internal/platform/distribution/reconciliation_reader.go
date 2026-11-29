// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

type ReconciliationReader interface {
	FetchChannelChanges(context.Context, int64, string, int64) (mtproto.ChannelChanges, error)
	FetchChannelSnapshot(context.Context, int64, string, []int64) (mtproto.ChannelSnapshot, error)
}

func (s *Store) ReadReconciliation(ctx context.Context, reader ReconciliationReader, work ReconciliationWork, name string) (ReconciliationResult, error) {
	var ids []int64
	if work.Backfill.PTS > 0 {
		var err error
		ids, err = s.BackfillIDs(ctx, work)
		if err != nil {
			return ReconciliationResult{}, err
		}
	}
	return ReadReconciliationPage(ctx, reader, work, name, ids)
}

// ReadReconciliationPage is also used by the Edge collector, which receives
// the exact authorized history IDs in its work lease.
func ReadReconciliationPage(ctx context.Context, reader ReconciliationReader, work ReconciliationWork, name string, ids []int64) (ReconciliationResult, error) {
	channel := work.Rule.SourceChat
	if work.Side == ReconcileTarget {
		channel = work.Rule.TargetChat
	}
	if work.Backfill.PTS > 0 {
		return readBackfillPage(ctx, reader, channel, name, work, ids)
	}
	delta, err := reader.FetchChannelChanges(ctx, channel, name, work.PTS)
	if err != nil {
		return ReconciliationResult{}, err
	}
	result := reconciliationDelta(delta, work.Rule.ExternalNative())
	if work.Side == ReconcileSource && work.Rule.External != nil && result.State == ReconciliationCurrent {
		// The timeout on a successful difference is a fallback polling
		// interval. A socket update can wake this source before it expires.
		result.Delay = max(30*time.Second, delta.RetryAfter)
		result.Earliest = 0
	}
	return result, nil
}

func reconciliationDelta(delta mtproto.ChannelChanges, native bool) ReconciliationResult {
	result := ReconciliationResult{
		State: ReconciliationCurrent,
		PTS:   delta.PTS, Delay: max(5*time.Minute, delta.RetryAfter), Earliest: delta.RetryAfter,
	}
	switch {
	case delta.GapAnchor != nil:
		result.State, result.Delay, result.Anchor = ReconciliationBackfill, max(time.Second, delta.RetryAfter), delta.GapAnchor
		return result
	case delta.HistoryGap:
		result.State, result.Delay = ReconciliationGap, max(30*time.Minute, delta.RetryAfter)
	case !delta.Final:
		result.State, result.Delay = ReconciliationPaging, max(time.Second, delta.RetryAfter)
	}
	result.Changes = reconciliationMessages(delta.Messages, delta.SnapshotPTS, native)
	for _, id := range delta.Deleted {
		result.Changes = append(result.Changes, ReconciliationChange{Content: Content{ID: int64(id)}, Deleted: true})
	}
	return result
}

func readBackfillPage(ctx context.Context, reader ReconciliationReader, channel int64, name string, claim ReconciliationWork, ids []int64) (ReconciliationResult, error) {
	result := ReconciliationResult{
		State: ReconciliationBackfill, Delay: time.Second, Backfill: &BackfillPage{IDs: ids},
	}
	if len(ids) == 0 {
		return result, nil
	}
	snapshot, err := reader.FetchChannelSnapshot(ctx, channel, name, ids)
	if err != nil {
		return ReconciliationResult{}, err
	}
	if snapshot.PTS < claim.Backfill.PTS {
		return ReconciliationResult{}, errors.New("Telegram snapshot predates the history anchor")
	}
	result.Backfill.SnapshotPTS = snapshot.PTS
	result.Changes = reconciliationMessages(snapshot.Messages, snapshot.PTS, claim.Rule.ExternalNative())
	for _, id := range snapshot.Missing {
		result.Changes = append(result.Changes, ReconciliationChange{Content: Content{ID: id}, Unreadable: true})
	}
	return result, nil
}

func reconciliationMessages(messages []*mtproto.IncomingMessage, pts int64, native bool) []ReconciliationChange {
	var changes []ReconciliationChange
	for _, message := range messages {
		if message == nil {
			continue
		}
		var content Content
		var ok bool
		if native {
			content, ok = FromNativeMTProto(message)
		} else {
			content, ok = FromMTProto(message, message.EditDate != nil)
		}
		if ok {
			content.SourcePTS = pts
			changes = append(changes, ReconciliationChange{Content: content})
		}
	}
	return changes
}
