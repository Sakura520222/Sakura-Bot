// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/gotd/td/tgerr"
)

var errNativeTargetRights = errors.New("native destination does not grant publishing rights")
var errNativeSourceMissing = errors.New("native source message was not found")

type nativeForwardingTransport interface {
	PublishNativeForward(context.Context, Access, distribution.Batch, Peer, Peer) (nativeForwardResult, error)
}

type nativeForwardResult struct {
	account   forwardPage
	target    Peer
	outcome   distribution.Outcome
	attempted bool
}

func (s *Store) publishNativeForward(ctx context.Context, l lease, access Access, api nativeForwardingTransport) (bool, error) {
	ctx = l.ctx(ctx)
	b, err := s.distribution.ClaimNative(ctx, s.senderBotID, l.id)
	if err != nil || b == nil {
		return false, err
	}
	pre := b.FilterSource()
	if pre.Status == "" {
		pre = b.PrepareOutput()
	}
	var source, target Peer
	if pre.Status == "" {
		if err = s.bill.CheckResourceEntitlement(ctx, "userbots", 1); err != nil {
			if !errors.Is(err, billing.ErrEntitlementExceeded) && !errors.Is(err, billing.ErrSubscriptionReadOnly) {
				return true, err
			}
			pre = distribution.Outcome{Status: "blocked", Code: "native_userbot_plan"}
		} else {
			if source, err = s.readForwardingPeer(ctx, l, b.Rule.External.ID); err != nil {
				return true, err
			}
			if target, err = s.readManagedPeer(ctx, l, b.Rule.Target); err != nil {
				if errors.Is(err, ErrReauth) {
					return true, s.failure(ctx, l, "", err)
				}
				return true, err
			}
		}
	}
	// The account lease is renewed before entering the send transaction, which
	// holds that account row for at most one bounded MTProto operation.
	if err = s.update(ctx, l, "lease_until="+s.clockSQL()+"+45000"); err != nil {
		return true, err
	}
	var result nativeForwardResult
	var transportErr error
	var out distribution.Outcome
	err = s.distribution.DispatchNative(ctx, *b, pre, func(c context.Context, tx *database.TenantTx) error {
		return s.guardForwardingAccount(c, tx, l, b.Rule)
	}, func(c context.Context, current distribution.Batch) distribution.Outcome {
		work, cancel := context.WithTimeout(c, 25*time.Second)
		defer cancel()
		// The transaction already owns the fenced account row. The transport
		// must not open a second SQL connection while holding that row.
		lockedAccess := access
		lockedAccess.Guard = func(ctx context.Context) error { return ctx.Err() }
		result, transportErr = api.PublishNativeForward(work, lockedAccess, current, source, target)
		out = result.outcome
		if out.Status == "" {
			out = nativeForwardFailure(transportErr, result.attempted, current.Items[0].Attempts)
		}
		return out
	})
	if err != nil {
		return true, err
	}
	if errors.Is(transportErr, ErrReauth) || errors.Is(transportErr, ErrMismatch) {
		return true, s.failure(ctx, l, "", transportErr)
	}
	if out.Code == "telegram_429" {
		return true, s.update(ctx, l, "next_ms="+s.clockSQL()+"+?", out.Delay.Milliseconds())
	}
	if len(result.account.next) == 0 {
		return true, nil
	}
	// Peer/session checkpoints are account state. A lost cache update after a
	// confirmed delivery cannot put its durable mapping back in the queue.
	return true, s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.commitForwardingAccount(ctx, tx, l, b.Rule, result.account); err != nil {
			return err
		}
		if result.target.ID == 0 || result.target.Hash == 0 || mtproto.ChannelMarkedID(result.target.ID) != b.Rule.TargetChat {
			return nil
		}
		data, err := json.Marshal(result.target)
		if err != nil {
			return err
		}
		box, err := s.seal(l, "peer-"+b.Rule.Target, data)
		if err != nil {
			return err
		}
		return s.storeManagedPeer(ctx, tx, l, b.Rule.Target, box)
	})
}

func (s *Store) readManagedPeer(ctx context.Context, l lease, asset string) (Peer, error) {
	var box string
	err := s.db.Raw().QueryRowContext(ctx, `SELECT peer_box FROM userbot_peer_cache
 WHERE tenant_id=? AND account_id=? AND managed_chat_id=?`, l.tid, l.id, asset).Scan(&box)
	if errors.Is(err, sql.ErrNoRows) {
		return Peer{}, nil
	}
	if err != nil {
		return Peer{}, err
	}
	data, err := s.openBox(l, "peer-"+asset, box)
	var peer Peer
	if err != nil || json.Unmarshal(data, &peer) != nil {
		return Peer{}, ErrReauth
	}
	return peer, nil
}

func nativeForwardFailure(err error, attempted bool, attempts int) distribution.Outcome {
	if wait, limited := tgerr.AsFloodWait(err); limited {
		return distribution.Outcome{Status: "pending", Code: "telegram_429", Delay: max(time.Second, wait)}
	}
	switch {
	case errors.Is(err, errNativeTargetRights), tgerr.Is(err, "CHAT_WRITE_FORBIDDEN", "CHAT_ADMIN_REQUIRED", "USER_BANNED_IN_CHANNEL"):
		return distribution.Outcome{Status: "blocked", Code: "native_target_rights"}
	case errors.Is(err, ErrProtected), tgerr.Is(err, "CHAT_FORWARDS_RESTRICTED"):
		return distribution.Outcome{Status: "blocked", Code: "protected_content"}
	case errors.Is(err, ErrReauth), errors.Is(err, ErrMismatch):
		return distribution.Outcome{Status: "blocked", Code: "source_account_inactive"}
	case errors.Is(err, errNativeSourceMissing):
		return distribution.Outcome{Status: "conflict", Code: distribution.SourceHistoryUnavailable}
	case attempted, errors.Is(err, mtproto.ErrUnconfirmedChannelForward):
		return distribution.Outcome{Status: "unknown", Code: "partial_or_missing_receipt"}
	default:
		return distribution.Outcome{Status: "pending", Code: "native_unavailable", Delay: 5 * time.Second << min(attempts, 5), CountFailure: true}
	}
}
