// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/gotd/td/tgerr"
)

type channelChangesReader interface {
	distribution.ReconciliationReader
	SelfID() int64
	IsConnected() bool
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
		result, err = r.distribution.ReadReconciliation(work, reader, *claim, name)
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
