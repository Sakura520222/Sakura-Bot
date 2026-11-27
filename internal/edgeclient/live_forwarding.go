// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgeclient

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
)

const forwardWatchRefresh = 30 * time.Second

type edgeForwardUpdates interface {
	RunForwardingUpdates(context.Context, userbotpool.Access, []string, func(map[int64]int64), func(context.Context, userbotpool.Transport) error) ([]byte, error)
}

func (a Agent) runForwardUpdates(ctx context.Context, instance string) error {
	transport, ok := a.Telegram.(edgeForwardUpdates)
	p := &a.Vault.Profile
	if !ok || len(p.Session) == 0 {
		return nil
	}
	sources, err := a.forwardSources(ctx)
	if err != nil || len(sources) == 0 {
		return err
	}
	chats := make([]int64, 0, len(sources))
	for _, source := range sources {
		chats = append(chats, source.Chat)
	}
	hints := userbotpool.NewSourceHints(chats)
	rules := make([]string, 0, min(len(sources), userbotpool.ChannelShortPollLimit))
	for _, source := range sources[:min(len(sources), userbotpool.ChannelShortPollLimit)] {
		rules = append(rules, source.Rule)
		hints.Add(map[int64]int64{source.Chat: 0})
	}
	key, generation := p.Key, p.Generation
	access := userbotpool.Access{Session: p.Session, Expected: p.TelegramID, Guard: func(c context.Context) error {
		return a.Wire.call(c, "hello", struct{}{}, nil, key, generation)
	}}
	next, err := transport.RunForwardingUpdates(ctx, access, rules, hints.Add, func(c context.Context, live userbotpool.Transport) error {
		relay := a
		relay.Telegram = live
		return relay.watchForwarding(c, instance, sources, hints)
	})
	if errors.Is(err, userbotpool.ErrReauth) || errors.Is(err, userbotpool.ErrMismatch) {
		clear(p.Session)
		p.Session = nil
		return errors.Join(err, a.Vault.Save())
	}
	if err != nil || ctx.Err() != nil {
		return err
	}
	if len(next) > 0 && !bytes.Equal(p.Session, next) {
		p.Session = next
		return a.Vault.Save()
	}
	return nil
}

func (a Agent) forwardSources(ctx context.Context) ([]edgerelay.ForwardSource, error) {
	p := &a.Vault.Profile
	var reply struct {
		Sources []edgerelay.ForwardSource `json:"sources"`
	}
	if err := a.Wire.call(ctx, "forward-watch", struct{}{}, &reply, p.Key, p.Generation); err != nil {
		var api *APIError
		if errors.As(err, &api) && api.Status == http.StatusNotFound {
			return nil, nil // Archive-only servers continue to support their original polling protocol.
		}
		return nil, err
	}
	allowed := reply.Sources[:0]
	for _, source := range reply.Sources {
		kind, _ := mtproto.ParseMarkedPeerID(source.Chat)
		if kind != mtproto.PeerKindChannel || !edgerelay.ID.MatchString(source.Rule) {
			return nil, edgerelay.ErrInput
		}
		if p.Allowed[source.Chat].MaxDays > 0 {
			allowed = append(allowed, source)
		}
	}
	return allowed, nil
}

func (a Agent) watchForwarding(ctx context.Context, instance string, sources []edgerelay.ForwardSource, hints *userbotpool.SourceHints) error {
	checkAt := time.Now().Add(forwardWatchRefresh)
	var nextPoll time.Time
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		now := time.Now()
		if !now.Before(checkAt) {
			current, err := a.forwardSources(ctx)
			if err != nil || !slices.Equal(current, sources) {
				return err
			}
			checkAt = now.Add(forwardWatchRefresh)
		}
		if batch := hints.Take(); len(batch) > 0 {
			if err := a.wakeForwarding(ctx, batch); err != nil {
				return err
			}
			nextPoll = time.Time{}
		}
		if !now.Before(nextPoll) {
			delay, err := a.stepDelay(ctx, instance)
			if err != nil {
				return err
			}
			nextPoll = time.Now().Add(delay)
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	return ctx.Err()
}

func (a Agent) wakeForwarding(ctx context.Context, hints map[int64]int64) error {
	p := &a.Vault.Profile
	keys := slices.Sorted(maps.Keys(hints))
	for chunk := range slices.Chunk(keys, edgerelay.MaxForwardHints) {
		batch := make(map[int64]int64, len(chunk))
		for _, chat := range chunk {
			batch[chat] = hints[chat]
		}
		if err := a.Wire.call(ctx, "forward-wake", batch, nil, p.Key, p.Generation); err != nil {
			return err
		}
	}
	return nil
}
