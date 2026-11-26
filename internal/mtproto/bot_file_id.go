// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mtproto

import (
	"github.com/gotd/td/fileid"
	"github.com/gotd/td/tg"
)

// BotFileID encodes the handle received by this same bot's MTProto session.
func (m *MediaAttachment) BotFileID() string {
	if m == nil {
		return ""
	}
	var f fileid.FileID
	switch v := m.Raw.(type) {
	case *tg.MessageMediaPhoto:
		p, ok := v.Photo.(*tg.Photo)
		if !ok || p == nil {
			return ""
		}
		_, _, _, size := selectLargestPhotoSize(p.Sizes)
		if len(size) != 1 {
			return ""
		}
		f = fileid.FromPhoto(p, rune(size[0]))
	case *tg.MessageMediaDocument:
		d, ok := v.Document.(*tg.Document)
		if !ok || d == nil {
			return ""
		}
		f = fileid.FromDocument(d)
	default:
		return ""
	}
	out, e := fileid.EncodeFileID(f)
	if e != nil {
		return ""
	}
	return out
}

func (m *IncomingMessage) BotReplyContext() (peer int64, thread int, business bool) {
	peer = m.ChatID
	raw, ok := m.Raw.(*tg.Message)
	if !ok || raw == nil {
		return peer, 0, false
	}
	business = raw.ViaBusinessBotID != 0
	if h, ok := raw.ReplyTo.(*tg.MessageReplyHeader); ok && h != nil {
		if h.ReplyToPeerID != nil {
			peer = PeerMarkedID(h.ReplyToPeerID)
		}
		if h.ForumTopic {
			thread = h.ReplyToTopID
			if thread <= 0 {
				thread = h.ReplyToMsgID
			}
		}
	}
	return peer, thread, business
}
