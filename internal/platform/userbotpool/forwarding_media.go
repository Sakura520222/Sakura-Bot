// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/gotd/td/tgerr"
)

var (
	errForwardingMediaChanged = errors.New("public source attachment changed")
	errForwardingMediaMissing = errors.New("public source attachment unavailable")
	errForwardingMediaStore   = errors.New("shared media storage unavailable")
)

type forwardingMediaPage struct {
	account  forwardPage
	data     []byte
	filename string
}

type forwardingMediaTransport interface {
	ReadForwardingMedia(context.Context, Access, distribution.ExternalMediaWork, Peer) (forwardingMediaPage, error)
}

func (s *Store) forwardingMediaDue() string {
	bot := strconv.FormatInt(s.senderBotID, 10)
	return ` OR EXISTS (
 SELECT 1 FROM forwarding_rules r
 JOIN managed_chats t ON t.tenant_id=r.tenant_id AND t.community_id=r.community_id AND t.id=r.target_asset AND t.enabled=TRUE AND t.chat_type='channel'
 JOIN forward_message_mappings m ON m.tenant_id=r.tenant_id AND m.community_id=r.community_id AND m.rule_id=r.id
 WHERE r.tenant_id=a.tenant_id AND r.source_userbot=a.id AND r.external_source IS NOT NULL AND r.enabled=TRUE
   AND m.bot_id=` + bot + ` AND m.source_deleted=FALSE AND m.media_pending=TRUE
   AND m.sync_status IN ('pending','working') AND m.due_at<=` + s.clockSQL() + `)`
}

func (s *Store) collectForwardingMedia(ctx context.Context, l lease, access Access, api forwardingMediaTransport) (bool, error) {
	ctx = l.ctx(ctx)
	w, err := s.distribution.NextExternalMedia(ctx, l.id, s.senderBotID)
	if err != nil || w == nil {
		return false, err
	}
	var page forwardingMediaPage
	var asset mediaassets.Asset
	switch {
	case s.media == nil:
		err = errForwardingMediaStore
	case distribution.ExternalMediaLimit(w.Mapping.Desired.Kind) == 0 || w.Mapping.Desired.Media.Unique == "":
		err = mediaassets.ErrInvalid
	default:
		err = s.bill.CheckResourceEntitlement(ctx, "userbots", 1)
		if err == nil {
			var peer Peer
			peer, err = s.readForwardingPeer(ctx, l, w.Rule.External.ID)
			if err != nil {
				return true, err
			}
			page, err = api.ReadForwardingMedia(ctx, access, *w, peer)
		}
		if err == nil {
			if err = access.Guard(ctx); err != nil {
				return true, err
			}
			asset, err = s.media.StageForwarding(ctx, w.Rule.Community, page.filename, page.data)
			page.data = nil
		}
	}
	if errors.Is(err, ErrReauth) || errors.Is(err, ErrMismatch) {
		return true, s.failure(ctx, l, "", err)
	}
	if errors.Is(err, ErrLease) || ctx.Err() != nil {
		return true, nil
	}
	var result distribution.Outcome
	if err != nil {
		result = forwardingMediaFailure(err, w.Mapping.Attempts)
		if wait, limited := tgerr.AsFloodWait(err); limited {
			result.Delay = max(time.Second, wait)
			if err := s.update(ctx, l, "next_ms="+s.clockSQL()+"+?", result.Delay.Milliseconds()); err != nil {
				return true, err
			}
		}
	}
	return true, s.distribution.FinishExternalMedia(ctx, *w, asset.ID, result, func(c context.Context, tx *database.TenantTx) error {
		if err := s.commitForwardingAccount(c, tx, l, w.Rule, page.account); err != nil {
			return err
		}
		if asset.ID != "" {
			return s.media.AttachForwarding(c, tx, w.Rule.Community, asset)
		}
		return nil
	})
}

func forwardingMediaFailure(err error, attempts int) distribution.Outcome {
	switch {
	case errors.Is(err, ErrProtected):
		return distribution.Outcome{Status: "blocked", Code: "protected_content"}
	case errors.Is(err, errForwardingMediaMissing):
		return distribution.Outcome{Status: "conflict", Code: distribution.SourceHistoryUnavailable}
	case errors.Is(err, errForwardingMediaChanged):
		return distribution.Outcome{Status: "pending", Code: "external_media_changed", Delay: 30 * time.Second}
	case errors.Is(err, mtproto.ErrMediaTooLarge):
		return distribution.Outcome{Status: "blocked", Code: "external_media_too_large"}
	case errors.Is(err, mediaassets.ErrInvalid):
		return distribution.Outcome{Status: "blocked", Code: "external_media_unsupported"}
	case errors.Is(err, errForwardingMediaStore):
		return distribution.Outcome{Status: "failed", Code: "external_media_storage"}
	case errors.Is(err, billing.ErrEntitlementExceeded), errors.Is(err, billing.ErrSubscriptionReadOnly):
		return distribution.Outcome{Status: "failed", Code: "external_media_quota"}
	default:
		return distribution.Outcome{Status: "pending", Code: "external_media_waiting", Delay: 5 * time.Second << min(attempts, 5), CountFailure: true}
	}
}
