// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package publishing

import (
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
)

var ErrInput = errors.New("invalid channel publication")

type Message struct {
	Text     string                 `json:"text"`
	Entities []models.MessageEntity `json:"entities"`
}

// Render uses the same Telegram Markdown parser that formats native messages.
// Passing entities explicitly avoids a second Markdown parse in the Bot API.
func Render(markdown string) (Message, error) {
	if len(markdown) > 32768 || !utf8.ValidString(markdown) {
		return Message{}, ErrInput
	}
	plain, spans := mtproto.ParseMarkdownSpans(markdown)
	if strings.TrimSpace(plain) == "" || mtproto.UTF16Len(plain) > 4096 {
		return Message{}, ErrInput
	}
	out := Message{Text: plain, Entities: make([]models.MessageEntity, 0, len(spans))}
	for _, span := range spans {
		entity := models.MessageEntity{
			Type: models.MessageEntityType(span.Kind), Offset: span.Offset, Length: span.Length,
		}
		switch span.Kind {
		case "bold", "italic", "code", "underline", "spoiler", "blockquote":
		case "strike":
			entity.Type = "strikethrough"
		case "pre":
			entity.Language = span.Language
		case "text_url":
			u, err := url.Parse(span.URL)
			if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
				return Message{}, ErrInput
			}
			entity.Type, entity.URL = "text_link", u.String()
		case "url", "mention":
			continue
		default:
			return Message{}, ErrInput
		}
		out.Entities = append(out.Entities, entity)
	}
	if !distribution.ValidTextEntities(plain, out.Entities) {
		return Message{}, ErrInput
	}
	return out, nil
}
