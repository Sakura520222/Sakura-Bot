// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

func (t Telegram) ReadForwardingMedia(ctx context.Context, access Access, w distribution.ExternalMediaWork, cached Peer) (forwardingMediaPage, error) {
	limit := distribution.ExternalMediaLimit(w.Mapping.Desired.Kind)
	if w.Rule.External == nil || limit == 0 || w.Mapping.SourceID <= 0 {
		return forwardingMediaPage{}, ErrInput
	}
	work, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var page forwardingMediaPage
	next, err := t.runClient(work, access, func(c context.Context, native *telegram.Client) error {
		var err error
		client := mtproto.NewClientFromTelegram(native, mtproto.WithSelf(access.Expected, ""))
		page, err = readForwardingMediaPage(c, client, w, cached, limit)
		return err
	})
	page.account.next = next
	return page, err
}

func readForwardingMediaPage(ctx context.Context, client *mtproto.Client, w distribution.ExternalMediaWork, cached Peer, limit int64) (forwardingMediaPage, error) {
	var page forwardingMediaPage
	api, origin := client.API(), *w.Rule.External
	channel, name, peer, err := verifiedPublicChannel(ctx, api, origin, cached)
	if err != nil {
		return page, err
	}
	client.Peers().ApplyUsersChats(nil, []tg.ChatClass{channel})
	msg, err := forwardingMediaMessage(ctx, client, w, name)
	if err != nil {
		return page, err
	}
	attachment := msg.Media
	data, err := client.DownloadMediaBytes(ctx, attachment, limit)
	if err != nil {
		return page, err
	}
	_, name, peer, err = verifiedPublicChannel(ctx, api, origin, peer)
	if err != nil {
		return page, err
	}
	if _, err = forwardingMediaMessage(ctx, client, w, name); err != nil {
		return page, err
	}
	page.account.peer, page.account.name = peer, name
	page.data, page.filename = data, forwardingFilename(attachment, w.Mapping.Desired.Kind)
	return page, nil
}

func forwardingMediaMessage(ctx context.Context, client *mtproto.Client, w distribution.ExternalMediaWork, username string) (*mtproto.IncomingMessage, error) {
	msg, err := client.FetchChannelMessage(ctx, w.Rule.SourceChat, username, w.Mapping.SourceID)
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, errForwardingMediaMissing
	}
	c, ok := distribution.FromMTProto(msg, msg.EditDate != nil)
	if msg.ProtectedContent || c.Protected {
		return nil, ErrProtected
	}
	if !ok || msg.ChatID != w.Rule.SourceChat || int64(msg.ID) != w.Mapping.SourceID || msg.Media == nil ||
		c.Kind != w.Mapping.Desired.Kind || c.Media.Unique != w.Mapping.Desired.Media.Unique {
		return nil, errForwardingMediaChanged
	}
	return msg, nil
}

func forwardingFilename(attachment *mtproto.MediaAttachment, kind string) string {
	if attachment.FileName != "" {
		return attachment.FileName
	}
	switch kind {
	case "photo":
		return "image.jpg"
	case "voice":
		return "voice.ogg"
	case "audio":
		if attachment.MimeType == "audio/mp4" || attachment.MimeType == "audio/x-m4a" {
			return "audio.m4a"
		}
		return "audio.mp3"
	case "video", "video_note", "animation":
		return "video.mp4"
	case "sticker":
		switch attachment.MimeType {
		case "application/x-tgsticker":
			return "sticker.tgs"
		case "video/webm":
			return "sticker.webm"
		default:
			return "sticker.webp"
		}
	default:
		return "attachment.bin"
	}
}
