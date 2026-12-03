// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"slices"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func (t Telegram) PublishNativeForward(ctx context.Context, access Access, batch distribution.Batch, sourcePeer, targetPeer Peer) (nativeForwardResult, error) {
	if !batch.Rule.ExternalNative() || !batch.Publish || len(batch.Items) == 0 || len(batch.Items) > 10 {
		return nativeForwardResult{}, ErrInput
	}
	var result nativeForwardResult
	next, err := t.runClient(ctx, access, func(c context.Context, native *telegram.Client) error {
		client := mtproto.NewClientFromTelegram(native, mtproto.WithSelf(access.Expected, ""))
		var publishErr error
		result, publishErr = publishNativeOnClient(c, client, batch, sourcePeer, targetPeer)
		return publishErr
	})
	result.account.next = next
	return result, err
}

func publishNativeOnClient(ctx context.Context, client *mtproto.Client, batch distribution.Batch, sourcePeer, targetPeer Peer) (nativeForwardResult, error) {
	var result nativeForwardResult
	api := client.API()
	if api == nil {
		return result, ErrInput
	}
	target, to, err := verifiedNativeDestination(ctx, client, batch.Rule.TargetChat, targetPeer)
	if err != nil {
		return result, err
	}
	source, name, from, err := verifiedPublicChannel(ctx, api, *batch.Rule.External, sourcePeer)
	if err != nil {
		return result, err
	}
	client.Peers().ApplyUsersChats(nil, []tg.ChatClass{source, target})
	result.account.peer, result.account.name, result.target = from, name, to
	ids := make([]int, 0, len(batch.Items))
	sourceIDs := make([]int64, 0, len(batch.Items))
	keys := make([]int64, 0, len(batch.Items))
	for _, m := range batch.Items {
		if m.SourceID <= 0 || m.SourceID > math.MaxInt32 || m.ID == "" {
			return result, ErrInput
		}
		ids = append(ids, int(m.SourceID))
		sourceIDs = append(sourceIDs, m.SourceID)
		keys = append(keys, nativeRandomID(m.ID))
	}
	origin, err := nativeSourcePosts(ctx, client, batch.Rule.SourceChat, name, sourceIDs)
	if err != nil {
		return result, err
	}
	reviewed := batch.Rule.RequiresReview()
	if reviewed || batch.Rule.Filters != nil {
		matches := distribution.Mapping.MatchesNativeSource
		if reviewed {
			matches = distribution.Mapping.MatchesReviewedSource
		}
		for _, m := range batch.Items {
			if !matches(m, origin[m.SourceID]) {
				result.outcome = distribution.Outcome{Status: "pending", Code: "review_source_changed", Delay: 30 * time.Second}
				return result, nil
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.attempted = true
	receipts, err := client.ForwardChannel(ctx,
		tg.InputPeerChannel{ChannelID: from.ID, AccessHash: from.Hash},
		tg.InputPeerChannel{ChannelID: to.ID, AccessHash: to.Hash}, ids, keys)
	if err != nil {
		return result, err
	}
	targetSnapshot, err := client.FetchChannelSnapshot(ctx, batch.Rule.TargetChat, "", receipts)
	if err != nil {
		// The send already returned. Read failures cannot authorize a retry.
		return result, mtproto.ErrUnconfirmedChannelForward
	}
	result.outcome, err = nativeForwardOutcome(batch.Rule.SourceChat, batch.Rule.TargetChat, sourceIDs, receipts, origin, targetSnapshot)
	return result, err
}

func nativeRandomID(mappingID string) int64 {
	digest := sha256.Sum256(append([]byte("sakura-native-forward/"), mappingID...))
	id := int64(binary.BigEndian.Uint64(digest[:8]))
	if id == 0 {
		return 1
	}
	return id
}

func verifiedNativeDestination(ctx context.Context, client *mtproto.Client, markedID int64, cached Peer) (*tg.Channel, Peer, error) {
	kind, rawID := mtproto.ParseMarkedPeerID(markedID)
	if kind != mtproto.PeerKindChannel || rawID <= 0 {
		return nil, Peer{}, errNativeTargetRights
	}
	peer := cached
	if peer.ID != rawID || peer.Hash == 0 {
		info, err := client.FindJoinedChannel(ctx, markedID)
		if err != nil {
			return nil, Peer{}, err
		}
		if info == nil || !info.Broadcast || info.AccessHash == 0 {
			return nil, Peer{}, errNativeTargetRights
		}
		peer = Peer{ID: rawID, Hash: info.AccessHash}
	}
	api := client.API()
	if api == nil {
		return nil, Peer{}, ErrInput
	}
	res, err := api.ChannelsGetChannels(ctx, []tg.InputChannelClass{&tg.InputChannel{ChannelID: rawID, AccessHash: peer.Hash}})
	if tgerr.Is(err, "CHANNEL_PRIVATE", "CHANNEL_INVALID", "PEER_ID_INVALID") {
		return nil, Peer{}, errNativeTargetRights
	}
	if err != nil {
		return nil, Peer{}, err
	}
	for _, item := range res.GetChats() {
		ch, ok := item.(*tg.Channel)
		if !ok || ch.ID != rawID {
			continue
		}
		rights, admin := ch.GetAdminRights()
		if ch.Min || ch.Left || ch.Restricted || !ch.Broadcast || (!ch.Creator && (!admin || !rights.PostMessages)) {
			break
		}
		if hash, ok := ch.GetAccessHash(); ok && hash != 0 {
			peer.Hash = hash
		} else {
			ch.SetAccessHash(peer.Hash)
		}
		return ch, peer, nil
	}
	return nil, Peer{}, errNativeTargetRights
}

func nativeSourcePosts(ctx context.Context, client *mtproto.Client, source int64, name string, ids []int64) (map[int64]distribution.Content, error) {
	snapshot, err := client.FetchChannelSnapshot(ctx, source, name, ids)
	if err != nil {
		return nil, err
	}
	posts := make(map[int64]distribution.Content, len(ids))
	for _, msg := range snapshot.Messages {
		content, ok := distribution.FromNativeMTProto(msg)
		if !ok || msg.ChatID != source || !slices.Contains(ids, content.ID) {
			return nil, errNativeSourceMissing
		}
		if content.Protected {
			return nil, ErrProtected
		}
		posts[content.ID] = content
	}
	if len(posts) != len(ids) {
		return nil, errNativeSourceMissing
	}
	return posts, nil
}

func nativeForwardOutcome(source, target int64, srcIDs, receipts []int64, origin map[int64]distribution.Content, snapshot mtproto.ChannelSnapshot) (distribution.Outcome, error) {
	posts := make(map[int64]distribution.Content, len(receipts))
	for _, msg := range snapshot.Messages {
		content, ok := distribution.FromNativeMTProto(msg)
		if !ok || msg.ChatID != target || !slices.Contains(receipts, content.ID) || content.Forward == nil || posts[content.ID].ID != 0 {
			return distribution.Outcome{}, mtproto.ErrUnconfirmedChannelForward
		}
		// A protected target still has a confirmed delivery, even though a
		// later mutation cannot compare its payload.
		if content.Kind == "" {
			content.Kind = "native_opaque"
		}
		posts[content.ID] = content
	}
	if len(receipts) != len(srcIDs) || len(posts) != len(receipts) {
		return distribution.Outcome{}, mtproto.ErrUnconfirmedChannelForward
	}
	out := distribution.Outcome{Status: "sent", IDs: receipts}
	var album string
	for i, id := range receipts {
		content, sent := posts[id]
		initial, known := origin[srcIDs[i]]
		if !sent || !known || !sameNativeOrigin(source, initial, content) {
			return distribution.Outcome{}, mtproto.ErrUnconfirmedChannelForward
		}
		if len(receipts) > 1 {
			if content.Album == "" || (album != "" && album != content.Album) {
				return distribution.Outcome{}, mtproto.ErrUnconfirmedChannelForward
			}
			album = content.Album
		}
		out.Applied = append(out.Applied, content)
	}
	return out, nil
}

func sameNativeOrigin(source int64, initial, delivered distribution.Content) bool {
	if initial.Forward != nil {
		return *initial.Forward == *delivered.Forward
	}
	return delivered.Forward.Peer == source && int64(delivered.Forward.Post) == initial.ID &&
		int64(delivered.Forward.Date) == initial.Published
}
