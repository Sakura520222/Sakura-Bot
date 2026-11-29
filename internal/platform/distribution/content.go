// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/go-telegram/bot/models"
)

type Media struct {
	File   string `json:"file_id,omitempty"`
	Unique string `json:"file_unique_id"`
	Origin string `json:"source_file_unique_id,omitempty"`
	Size   int64  `json:"file_size,omitempty"`
}
type ForwardOrigin struct {
	Peer int64  `json:"peer"`
	Post int    `json:"post"`
	Date int    `json:"date"`
	Name string `json:"name,omitempty"`
}

type Content struct {
	ID           int64                  `json:"message_id"`
	Published    int64                  `json:"date"`
	Changed      int64                  `json:"changed"`
	Text         string                 `json:"text"`
	Entities     []models.MessageEntity `json:"entities,omitempty"`
	Rich         []byte                 `json:"rich_mtproto,omitempty"`
	Kind         string                 `json:"kind"`
	Media        Media                  `json:"media,omitempty"`
	Forward      *ForwardOrigin         `json:"forward,omitempty"`
	Forwarded    bool                   `json:"forwarded,omitempty"`
	OriginKnown  bool                   `json:"origin_known,omitempty"`
	Album        string                 `json:"album,omitempty"`
	ReplyTo      int64                  `json:"reply_to,omitempty"`
	Spoiler      bool                   `json:"has_media_spoiler,omitempty"`
	CaptionAbove bool                   `json:"show_caption_above_media,omitempty"`
	Protected    bool                   `json:"protected,omitempty"`
	Edited       bool                   `json:"edited,omitempty"`
	FooterAnchor bool                   `json:"footer_anchor,omitempty"`
	SourcePTS    int64                  `json:"-"`
}
type post struct {
	Rich            []byte                 `json:"-"`
	ID              int64                  `json:"message_id"`
	Date            int64                  `json:"date"`
	EditDate        int64                  `json:"edit_date"`
	Text            string                 `json:"text"`
	Caption         string                 `json:"caption"`
	Entities        []models.MessageEntity `json:"entities"`
	CaptionEntities []models.MessageEntity `json:"caption_entities"`
	Protected       bool                   `json:"has_protected_content"`
	Paid            bool                   `json:"is_paid_post"`
	ForwardOrigin   json.RawMessage        `json:"forward_origin"`
	Forwarded       bool                   `json:"-"`
	Spoiler         bool                   `json:"has_media_spoiler"`
	CaptionAbove    bool                   `json:"show_caption_above_media"`
	Album           string                 `json:"media_group_id"`
	Reply           *struct {
		ID int64 `json:"message_id"`
	} `json:"reply_to_message"`
	Photos    []Media   `json:"photo"`
	Video     *Media    `json:"video"`
	Audio     *Media    `json:"audio"`
	Document  *Media    `json:"document"`
	Animation *Media    `json:"animation"`
	Voice     *Media    `json:"voice"`
	Sticker   *Media    `json:"sticker"`
	VideoNote *Media    `json:"video_note"`
	Poll      *struct{} `json:"poll"`
}

func DecodeUpdate(raw json.RawMessage) (Content, bool) {
	var u struct {
		Post *post `json:"channel_post"`
		Edit *post `json:"edited_channel_post"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return Content{}, false
	}
	m := u.Post
	if u.Edit != nil {
		m = u.Edit
	}
	return normalizePost(m, u.Edit != nil)
}

// DecodeReceipt captures the destination's actual file identity after upload.
func DecodeReceipt(raw json.RawMessage, target int64) (Content, bool) {
	var m struct {
		post
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
	}
	if json.Unmarshal(raw, &m) != nil || m.Chat.ID != target || m.Paid {
		return Content{}, false
	}
	// The sender already has this exact result even if the destination protects it.
	m.Protected = false
	return normalizePost(&m.post, false)
}
func normalizePost(m *post, edited bool) (Content, bool) {
	if m == nil || m.ID <= 0 || m.Date <= 0 || len(m.Album) > 96 {
		return Content{}, false
	}
	c := Content{ID: m.ID, Published: m.Date, Changed: m.Date, Edited: edited, Album: m.Album, Protected: m.Protected || m.Paid, Spoiler: m.Spoiler, CaptionAbove: m.CaptionAbove}
	if c.Edited {
		if m.EditDate < m.Date {
			return Content{}, false
		}
		c.Changed = m.EditDate
	}
	if c.Protected {
		return c, true
	}
	c.OriginKnown = true
	c.Forwarded = m.Forwarded || (len(m.ForwardOrigin) > 0 && string(m.ForwardOrigin) != "null")
	if m.Reply != nil {
		c.ReplyTo = m.Reply.ID
	}
	c.Text, c.Entities = m.Caption, m.CaptionEntities
	switch {
	case len(m.Photos) > 0:
		c.Kind, c.Media = "photo", m.Photos[len(m.Photos)-1]
	case m.Animation != nil:
		c.Kind, c.Media = "animation", *m.Animation
	case m.Video != nil:
		c.Kind, c.Media = "video", *m.Video
	case m.Document != nil:
		c.Kind, c.Media = "document", *m.Document
	case m.Audio != nil:
		c.Kind, c.Media = "audio", *m.Audio
	case m.Voice != nil:
		c.Kind, c.Media = "voice", *m.Voice
	case m.Sticker != nil:
		c.Kind, c.Media = "sticker", *m.Sticker
	case m.VideoNote != nil:
		c.Kind, c.Media = "video_note", *m.VideoNote
	case m.Poll != nil:
		c.Kind = "poll"
	case m.Text != "" || len(m.Rich) != 0:
		c.Kind, c.Text, c.Entities = "text", m.Text, m.Entities
		c.Rich = m.Rich
	default:
		return Content{}, false
	}
	if len(c.Rich) == 0 && (len(c.Text) > 16384 || len(c.Media.File) > 2048 || !ValidTextEntities(c.Text, c.Entities)) {
		return Content{}, false
	}
	return c, true
}

// ValidTextEntities checks Telegram's UTF-16 offsets against rune boundaries.
func ValidTextEntities(text string, entities []models.MessageEntity) bool {
	if len(entities) > 128 {
		return false
	}
	if len(entities) == 0 {
		return true
	}
	bounds := map[int]bool{0: true}
	n := 0
	for _, ch := range text {
		n += utf16.RuneLen(ch)
		bounds[n] = true
	}
	for _, e := range entities {
		if e.Offset < 0 || e.Offset > n || e.Length <= 0 || e.Length > n-e.Offset || !bounds[e.Offset] || !bounds[e.Offset+e.Length] {
			return false
		}
	}
	return true
}

func (c Content) hash() string {
	if len(c.Entities) == 0 {
		c.Entities = nil
	}
	mediaID := c.Media.Unique
	if c.Media.Origin != "" {
		mediaID = c.Media.Origin
	}
	fields := []any{c.Kind, c.Text, c.Entities, mediaID}
	if len(c.Rich) != 0 {
		fields = append(fields, mtproto.RichDocumentStructure(c.Rich))
	}
	raw, _ := json.Marshal(fields)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

// sourceHash describes the observed input, even when Applied contains a
// different publication. Telegram transport cursors and file references are
// deliberately outside this identity.
func (c Content) sourceHash() string {
	raw, _ := json.Marshal([]any{c.hash(), c.Album, c.ReplyTo, c.Forward, c.Forwarded, c.OriginKnown, c.Media.Size, c.Spoiler, c.CaptionAbove})
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}
func DeletedSourceNotice(locale string) string {
	return i18n.TLang(locale, "dist.source_deleted", nil)
}

func MarkDeleted(c Content, locale string) (Content, bool) {
	notice := DeletedSourceNotice(locale)
	if len(c.Rich) != 0 {
		return appendRichText(c, Content{Text: notice})
	}
	marker := "\n\n" + notice
	if c.Kind != "text" && c.Text == "" {
		marker = notice
	}
	if !c.fitsText(c.Text + marker) {
		return c, false
	}
	c.Text += marker
	return c, true
}

func (c Content) fitsText(text string) bool {
	if len(c.Rich) != 0 {
		return utf8.ValidString(text)
	}
	limit := 1024
	if c.Kind == "text" {
		limit = 4096
	}
	return utf8.ValidString(text) && utf8.RuneCountInString(text) <= limit
}
