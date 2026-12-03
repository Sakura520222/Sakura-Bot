// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/gotd/td/tgerr"
)

const originalForwardingIdle = 2 * time.Second

// RunOriginalForwarding uses the already connected original account to consume
// the managed distribution queue. It owns neither the MTProto connection nor
// the session storage.
func RunOriginalForwarding(ctx context.Context, rules *distribution.Store, media *mediaassets.Store, botID int64,
	current func() *mtproto.Client, dispatcher *mtproto.Dispatcher, log *slog.Logger) error {
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tenant.DefaultTenantID, CommunityID: tenant.DefaultCommunityID})
	hints := &SourceHints{pending: make(map[int64]int64), ready: make(chan struct{}, 1)}
	message := func(_ context.Context, msg *mtproto.IncomingMessage) {
		if msg != nil && msg.ChatID < 0 {
			hints.Add(map[int64]int64{msg.ChatID: 0})
		}
	}
	defer dispatcher.OnNewMessage(message)()
	defer dispatcher.OnMessageEdited(message)()
	defer dispatcher.OnMessageDeleted(func(_ context.Context, ev mtproto.DeletedMessagesEvent) {
		if ev.ChatID < 0 {
			hints.Add(map[int64]int64{ev.ChatID: int64(ev.ChannelPTS)})
		}
	})()
	mediaWake := make(chan struct{}, 1)
	mediaCtx, stopMedia := context.WithCancel(ctx)
	mediaDone := make(chan struct{})
	go func() {
		defer close(mediaDone)
		runOriginalForwardingMedia(mediaCtx, rules, media, botID, current, mediaWake, log)
	}()
	defer func() {
		stopMedia()
		<-mediaDone
	}()
	ticker := time.NewTicker(originalForwardingIdle)
	defer ticker.Stop()
	peers := make(map[string]Peer)
	targets := make(map[string]Peer)
	var previous *mtproto.Client
	var account int64
	var nativeAfter time.Time
	for ctx.Err() == nil {
		client := current()
		if client != nil && client.IsConnected() && client.SelfID() > 0 {
			id := client.SelfID()
			if account != id || previous != client {
				account = id
				previous = client
				clear(peers)
				clear(targets)
				nativeAfter = time.Time{}
			}
			guard := originalForwardingGuard(current, client, id)
			if changes := hints.Take(); len(changes) != 0 {
				if err := rules.WakeUserBotSources(ctx, distribution.OriginalUserBotID, botID, changes, guard); err != nil && ctx.Err() == nil {
					log.Warn("唤醒原实例 UserBot 转发失败", "error", err)
				}
			}
			collected, err := collectOriginalSource(ctx, rules, client, botID, peers, guard)
			if err != nil && !errors.Is(err, distribution.ErrConflict) && ctx.Err() == nil {
				log.Warn("原实例 UserBot 频道采集失败", "error", err)
			}
			if collected && err == nil {
				select {
				case mediaWake <- struct{}{}:
				default:
				}
			}
			var published bool
			var nativeErr error
			if !time.Now().Before(nativeAfter) {
				var wait time.Duration
				published, wait, nativeErr = publishOriginalNative(ctx, rules, client, botID, peers, targets, guard)
				if wait > 0 {
					nativeAfter = time.Now().Add(wait)
				}
				if nativeErr != nil && !errors.Is(nativeErr, distribution.ErrConflict) && ctx.Err() == nil {
					log.Warn("UserBot 原生转发稍后重试", "error", nativeErr)
				}
			}
			if (collected || published) && err == nil && nativeErr == nil {
				continue
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-hints.Ready():
		}
	}
	return nil
}

func originalForwardingGuard(current func() *mtproto.Client, client *mtproto.Client, id int64) func(context.Context, *database.TenantTx) error {
	return func(ctx context.Context, _ *database.TenantTx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		scope, err := tenant.RequireContext(ctx)
		if err != nil || scope.TenantID != tenant.DefaultTenantID || scope.CommunityID != tenant.DefaultCommunityID ||
			current() != client || !client.IsConnected() || client.SelfID() != id {
			return distribution.ErrConflict
		}
		return nil
	}
}

// Ordinary attachments have no per-item claim before download. Keep exactly
// one media consumer and leave the source/native lane free during transfers.
func runOriginalForwardingMedia(ctx context.Context, rules *distribution.Store, media *mediaassets.Store, botID int64,
	current func() *mtproto.Client, wake <-chan struct{}, log *slog.Logger) {
	ticker := time.NewTicker(originalForwardingIdle)
	defer ticker.Stop()
	peers := make(map[string]Peer)
	var previous *mtproto.Client
	var account int64
	var mediaAfter time.Time
	for ctx.Err() == nil {
		client := current()
		if client != nil && client.IsConnected() && client.SelfID() > 0 {
			id := client.SelfID()
			if previous != client || account != id {
				previous, account = client, id
				clear(peers)
				mediaAfter = time.Time{}
			}
			if !time.Now().Before(mediaAfter) {
				staged, wait, err := collectOriginalMedia(ctx, rules, media, client, botID, peers, originalForwardingGuard(current, client, id))
				if wait > 0 {
					mediaAfter = time.Now().Add(wait)
				}
				if err != nil && !errors.Is(err, distribution.ErrConflict) && ctx.Err() == nil {
					log.Warn("原实例 UserBot 媒体采集失败", "error", err)
				}
				if staged && err == nil && wait == 0 {
					continue
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
		}
	}
}

func publishOriginalNative(ctx context.Context, rules *distribution.Store, client *mtproto.Client, botID int64,
	peers, targets map[string]Peer, guard func(context.Context, *database.TenantTx) error) (bool, time.Duration, error) {
	b, err := rules.ClaimNative(ctx, botID, distribution.OriginalUserBotID)
	if err != nil || b == nil {
		return false, 0, err
	}
	pre := b.FilterSource()
	if pre.Status == "" {
		pre = b.PrepareOutput()
	}
	var wait time.Duration
	err = rules.DispatchNative(ctx, *b, pre, guard, func(c context.Context, current distribution.Batch) distribution.Outcome {
		work, cancel := context.WithTimeout(c, 25*time.Second)
		defer cancel()
		source, target := current.Rule.External.ID, current.Rule.Target
		result, err := publishNativeOnClient(work, client, current, peers[source], targets[target])
		if result.account.peer.ID != 0 && result.account.peer.Hash != 0 {
			peers[source] = result.account.peer
		}
		if result.target.ID != 0 && result.target.Hash != 0 {
			targets[target] = result.target
		}
		if result.outcome.Status != "" {
			return result.outcome
		}
		out := nativeForwardFailure(err, result.attempted, current.Items[0].Attempts)
		if out.Code == "telegram_429" {
			wait = out.Delay
		}
		return out
	})
	return true, wait, err
}

func collectOriginalSource(ctx context.Context, rules *distribution.Store, client *mtproto.Client, botID int64,
	peers map[string]Peer, guard func(context.Context, *database.TenantTx) error) (bool, error) {
	work, err := rules.ClaimUserBotReconciliation(ctx, botID, distribution.OriginalUserBotID)
	if err != nil || work == nil {
		return false, err
	}
	if work.Rule.Community != tenant.DefaultCommunityID {
		return false, distribution.ErrConflict
	}
	call, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	if err := rules.GuardCollected(call, *work); err != nil {
		return false, err
	}
	page, err := readForwardingPage(call, client, *work, peers[work.Rule.External.ID],
		func(c context.Context, reader distribution.ReconciliationReader, name string) (distribution.ReconciliationResult, error) {
			return rules.ReadReconciliation(c, reader, *work, name)
		})
	if err != nil {
		delay, state := time.Minute, distribution.ReconciliationUnavailable
		if errors.Is(err, ErrProtected) {
			delay, state = 5*time.Minute, distribution.ReconciliationProtected
		}
		if wait, ok := tgerr.AsFloodWait(err); ok {
			delay = max(delay, wait)
		}
		page.result = distribution.ReconciliationResult{State: state, Delay: delay, Earliest: delay}
	} else {
		peers[work.Rule.External.ID] = page.peer
	}
	return true, rules.FinishCollected(ctx, *work, page.result, guard)
}

func collectOriginalMedia(ctx context.Context, rules *distribution.Store, media *mediaassets.Store, client *mtproto.Client, botID int64,
	peers map[string]Peer, guard func(context.Context, *database.TenantTx) error) (bool, time.Duration, error) {
	if err := guard(ctx, nil); err != nil {
		return false, 0, err
	}
	work, err := rules.NextExternalMedia(ctx, distribution.OriginalUserBotID, botID)
	if err != nil || work == nil {
		return false, 0, err
	}
	if work.Rule.Community != tenant.DefaultCommunityID {
		return false, 0, distribution.ErrConflict
	}
	var asset mediaassets.Asset
	limit := distribution.ExternalMediaLimit(work.Mapping.Desired.Kind)
	switch {
	case media == nil:
		err = errForwardingMediaStore
	case limit == 0 || work.Mapping.Desired.Media.Unique == "":
		err = mediaassets.ErrInvalid
	default:
		call, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		page, readErr := readForwardingMediaPage(call, client, *work, peers[work.Rule.External.ID], limit)
		err = readErr
		if err == nil {
			if err := guard(call, nil); err != nil {
				return true, 0, err
			}
			peers[work.Rule.External.ID] = page.account.peer
			asset, err = media.StageForwarding(call, work.Rule.Community, page.filename, page.data)
		}
	}
	var outcome distribution.Outcome
	var mediaWait time.Duration
	if err != nil {
		outcome = forwardingMediaFailure(err, work.Mapping.Attempts)
		if wait, ok := tgerr.AsFloodWait(err); ok {
			mediaWait = max(time.Second, wait)
			outcome.Delay = mediaWait
		}
	}
	return true, mediaWait, rules.FinishExternalMedia(ctx, *work, asset.ID, outcome, func(c context.Context, tx *database.TenantTx) error {
		if err := guard(c, tx); err != nil || asset.ID == "" {
			return err
		}
		return media.AttachForwarding(c, tx, work.Rule.Community, asset)
	})
}
