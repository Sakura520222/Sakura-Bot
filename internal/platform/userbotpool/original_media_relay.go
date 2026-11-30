// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// PrepareOriginalForwardingMedia spools the source attachment to disk and uploads it
// under the main Bot account. It does not publish a Telegram message.
func PrepareOriginalForwardingMedia(ctx context.Context, current func() *mtproto.Client, sender *mtproto.Client, w distribution.ExternalMediaWork) (string, distribution.Outcome) {
	r, m := w.Rule, w.Mapping
	if r.Tenant != tenant.DefaultTenantID || r.Community != tenant.DefaultCommunityID || r.External == nil ||
		r.External.UserBot != distribution.OriginalUserBotID || r.ExternalNative() || m.Deleted || distribution.ExternalMediaLimit(m.Desired.Kind) == 0 {
		return "", distribution.Outcome{Status: "blocked", Code: "external_media_unsupported"}
	}
	source := current()
	if source == nil || !source.IsConnected() || source.API() == nil {
		return "", distribution.Outcome{Status: "pending", Code: "source_account_offline", Delay: 3 * time.Second}
	}
	if !sender.IsConnected() {
		return "", distribution.Outcome{Status: "pending", Code: "telegram_unavailable", Delay: time.Second}
	}
	var peer Peer
	read := func() (*mtproto.IncomingMessage, error) {
		api := source.API()
		if current() != source || !source.IsConnected() || api == nil {
			return nil, errForwardingMediaChanged
		}
		channel, name, next, err := verifiedPublicChannel(ctx, api, *w.Rule.External, peer)
		if err != nil {
			return nil, err
		}
		peer = next
		source.Peers().ApplyUsersChats(nil, []tg.ChatClass{channel})
		msg, err := forwardingMediaMessage(ctx, source, w, name)
		if err != nil {
			return nil, err
		}
		content, _ := distribution.FromMTProto(msg, msg.EditDate != nil)
		if content.Changed != m.Changed || content.Text != m.Desired.Text ||
			(m.Desired.Media.Size > 0 && content.Media.Size != m.Desired.Media.Size) {
			return nil, errForwardingMediaChanged
		}
		return msg, nil
	}
	msg, err := read()
	if err != nil {
		return "", forwardingMediaFailure(err, m.Attempts)
	}
	src := msg.Media
	var attributes []tg.DocumentAttributeClass
	if raw, ok := src.Raw.(*tg.MessageMediaDocument); ok && raw != nil {
		doc, ok := raw.Document.(*tg.Document)
		if !ok || doc == nil {
			return "", distribution.Outcome{Status: "blocked", Code: "external_media_unsupported"}
		}
		for _, attr := range doc.Attributes {
			if _, filename := attr.(*tg.DocumentAttributeFilename); !filename {
				attributes = append(attributes, attr)
			}
		}
	}
	if src.FileSize <= 0 {
		return "", distribution.Outcome{Status: "blocked", Code: "external_media_unsupported"}
	}
	dir, err := os.MkdirTemp("", "sakura-forwarding-media-")
	if err != nil {
		return "", forwardingMediaFailure(errForwardingMediaStore, m.Attempts)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "attachment")
	size, err := source.DownloadMediaToFile(ctx, src, path, src.FileSize)
	if err != nil {
		return "", forwardingMediaFailure(err, m.Attempts)
	}
	if size != src.FileSize {
		return "", forwardingMediaFailure(errForwardingMediaChanged, m.Attempts)
	}
	uploaded, err := sender.StageChannelMedia(ctx, r.TargetChat, r.TargetUsername, mtproto.MediaUpload{
		FilePath: path, FileName: forwardingFilename(src, m.Desired.Kind), MimeType: src.MimeType,
		ForceDocument: m.Desired.Kind == "document", DocumentAttributes: attributes,
	})
	if wait, ok := tgerr.AsFloodWait(err); ok {
		return "", distribution.Outcome{Status: "pending", Code: "telegram_429", Delay: max(time.Second, wait), CountFailure: true}
	}
	if err != nil {
		return "", forwardingMediaFailure(err, m.Attempts)
	}
	if _, err = read(); err != nil {
		return "", forwardingMediaFailure(err, m.Attempts)
	}
	id := uploaded.BotFileID()
	if id == "" || (uploaded.Kind != m.Desired.Kind && !(uploaded.Kind == "gif" && m.Desired.Kind == "animation")) {
		return "", distribution.Outcome{Status: "blocked", Code: "external_media_unsupported"}
	}
	return id, distribution.Outcome{}
}
