// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/go-telegram/bot/models"
	"github.com/gotd/td/tg"
)

// FromNativeMTProto keeps native-only payloads routable without staging bytes.
// An opaque payload may be forwarded but cannot be compared for target edits.
func FromNativeMTProto(msg *mtproto.IncomingMessage) (Content, bool) {
	if msg == nil {
		return Content{}, false
	}
	content, ok := FromMTProto(msg, msg.EditDate != nil)
	if !ok {
		if msg.ID <= 0 || msg.Date.IsZero() || !msg.IsBroadcast {
			return Content{}, false
		}
		if _, plain := msg.Raw.(*tg.Message); !plain {
			return Content{}, false
		}
		content = Content{ID: int64(msg.ID), Published: msg.Date.Unix(), Changed: msg.Date.Unix(), Kind: "native_opaque", Protected: msg.ProtectedContent, OriginKnown: true, Forwarded: msg.FwdFrom != nil}
		if msg.Media != nil {
			content.Media.Size = max(msg.Media.FileSize, 0)
		}
		if msg.EditDate != nil {
			content.Changed, content.Edited = msg.EditDate.Unix(), true
		}
		if msg.GroupedID != 0 {
			content.Album = strconv.FormatInt(msg.GroupedID, 10)
		}
	}
	if raw, ok := msg.Raw.(*tg.Message); ok && raw != nil {
		if fwd, ok := raw.GetFwdFrom(); ok {
			content.Forward = &ForwardOrigin{Peer: mtproto.PeerMarkedID(fwd.FromID), Post: fwd.ChannelPost, Date: fwd.Date, Name: fwd.FromName}
		}
	}
	content.Media.File = ""
	return content, true
}

// MatchesNativeSource verifies that a queued filter decision still covers the current MTProto post.
func (m Mapping) MatchesNativeSource(observed Content) bool {
	return observed.ID == m.SourceID && observed.Changed == m.Changed &&
		m.Desired.sourceHash() == observed.sourceHash()
}

func (s *Store) WantsNativeEvent(ctx context.Context, ch tenant.ManagedChat, msgID int64, edited bool) (bool, error) {
	row, e := s.scoped.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM forwarding_rules WHERE tenant_id=? AND community_id=? AND source_asset=? AND enabled=TRUE)
	 OR (? AND EXISTS(SELECT 1 FROM forward_message_mappings WHERE tenant_id=? AND community_id=? AND target_chat_id=? AND target_message_id=?))`, ch.TenantID, ch.CommunityID, ch.ID, edited, ch.TenantID, ch.CommunityID, ch.TelegramChatID, msgID)
	if e != nil {
		return false, e
	}
	var ok bool
	e = row.Scan(&ok)
	return ok, e
}

// FromMTProto uses the same UTF-16, media and content-policy checks as webhook posts.
func FromMTProto(msg *mtproto.IncomingMessage, edited bool) (Content, bool) {
	if msg == nil || msg.ID <= 0 || msg.Date.IsZero() || !msg.IsBroadcast {
		return Content{}, false
	}
	m := post{ID: int64(msg.ID), Date: msg.Date.Unix(), Protected: msg.ProtectedContent, Forwarded: msg.FwdFrom != nil}
	if raw, ok := msg.Raw.(*tg.Message); ok && raw != nil {
		m.CaptionAbove = raw.InvertMedia
		switch v := raw.Media.(type) {
		case *tg.MessageMediaPhoto:
			m.Spoiler = v.Spoiler
		case *tg.MessageMediaDocument:
			m.Spoiler = v.Spoiler
		case *tg.MessageMediaPaidMedia:
			m.Protected = true
		}
	}
	if edited {
		if msg.EditDate == nil {
			return Content{}, false
		}
		m.EditDate = msg.EditDate.Unix()
	}
	if msg.GroupedID != 0 {
		m.Album = strconv.FormatInt(msg.GroupedID, 10)
	}
	replyPeer, _, _ := msg.BotReplyContext()
	if msg.ReplyToMsgID > 0 && replyPeer == msg.ChatID {
		m.Reply = &struct {
			ID int64 `json:"message_id"`
		}{int64(msg.ReplyToMsgID)}
	}
	if m.Protected {
		return normalizePost(&m, edited)
	}
	if rich := mtproto.MessageRichContent(msg); rich != nil {
		raw, err := mtproto.EncodeRichDocument(rich)
		if err != nil {
			return Content{}, false
		}
		text, spans := mtproto.RichDocumentProjection(rich)
		m.Text, m.Entities, m.Rich = text, BotAPIEntities(spans), raw
		return normalizePost(&m, edited)
	}
	entities := BotAPIEntities(msg.Entities)
	if raw, ok := msg.Raw.(*tg.Message); ok && raw != nil {
		for _, entity := range raw.Entities {
			switch e := entity.(type) {
			case *tg.MessageEntityCustomEmoji:
				if e != nil {
					entities = append(entities, models.MessageEntity{Type: "custom_emoji", Offset: e.Offset, Length: e.Length,
						CustomEmojiID: strconv.FormatInt(e.DocumentID, 10)})
				}
			case *tg.MessageEntityBlockquote:
				if e != nil && e.Collapsed {
					for i := range entities {
						if entities[i].Type == "blockquote" && entities[i].Offset == e.Offset && entities[i].Length == e.Length {
							entities[i].Type = "expandable_blockquote"
						}
					}
				}
			}
		}
	}
	if msg.Media == nil || msg.Media.Kind == "webpage" {
		m.Text, m.Entities = msg.Text, entities
	} else {
		m.Caption, m.CaptionEntities = msg.Text, entities
		v := Media{File: msg.Media.BotFileID(), Unique: msg.Media.MediaID, Size: max(msg.Media.FileSize, 0)}
		switch msg.Media.Kind {
		case "photo":
			m.Photos = []Media{v}
		case "video":
			m.Video = &v
		case "audio":
			m.Audio = &v
		case "document":
			m.Document = &v
		case "gif":
			m.Animation = &v
		case "voice":
			m.Voice = &v
		case "sticker":
			m.Sticker = &v
		case "video_note":
			m.VideoNote = &v
		case "poll":
			m.Poll = &struct{}{}
		default:
			return Content{}, false
		}
	}
	return normalizePost(&m, edited)
}
