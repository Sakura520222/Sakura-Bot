// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"errors"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/gotd/td/tgerr"
)

type EdgeSourcePage struct {
	Result  distribution.ReconciliationResult
	Session []byte `json:"-"`
	Peer    Peer   `json:"-"`
}

func (t Telegram) ReadEdgeSource(ctx context.Context, access Access, work distribution.ReconciliationWork, peer Peer, ids []int64) (EdgeSourcePage, error) {
	page, err := t.ReadForwarding(ctx, access, work, peer, func(c context.Context, reader distribution.ReconciliationReader, name string) (distribution.ReconciliationResult, error) {
		return distribution.ReadReconciliationPage(c, reader, work, name, ids)
	})
	if err != nil {
		return EdgeSourcePage{}, err
	}
	for i := range page.result.Changes {
		content := &page.result.Changes[i].Content
		content.Media.File, content.Media.Origin, content.Forward = "", "", nil
	}
	return EdgeSourcePage{Result: page.result, Session: page.next, Peer: page.peer}, nil
}

type EdgeMediaPage struct {
	Data    []byte `json:"-"`
	Name    string
	Peer    Peer   `json:"-"`
	Session []byte `json:"-"`
}

func (t Telegram) ReadEdgeMedia(ctx context.Context, access Access, work distribution.ExternalMediaWork, peer Peer) (EdgeMediaPage, error) {
	page, err := t.ReadForwardingMedia(ctx, access, work, peer)
	if err != nil {
		return EdgeMediaPage{}, err
	}
	return EdgeMediaPage{Data: page.data, Name: page.filename, Peer: page.account.peer, Session: page.account.next}, nil
}

func EdgeForwardFault(err error) (string, int64) {
	if wait, ok := tgerr.AsFloodWait(err); ok {
		return "flood_wait", max(int64(1), int64(wait.Seconds())+1)
	}
	switch {
	case errors.Is(err, ErrProtected):
		return "access_denied", 0
	case errors.Is(err, ErrReauth), errors.Is(err, ErrMismatch):
		return "session_expired", 0
	case errors.Is(err, mtproto.ErrMediaTooLarge):
		return "too_large", 0
	case errors.Is(err, errForwardingMediaMissing):
		return "missing", 0
	case errors.Is(err, errForwardingMediaChanged):
		return "changed", 0
	default:
		return "unavailable", 0
	}
}
