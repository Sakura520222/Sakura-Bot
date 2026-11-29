// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

// BotAPIEntities translates explicit native UTF-16 spans without reparsing
// their text. Kinds common to both APIs, including spoiler, pass through.
func BotAPIEntities(spans []mtproto.EntitySpan) []models.MessageEntity {
	entities := make([]models.MessageEntity, 0, len(spans))
	for _, ent := range spans {
		t := ent.Kind
		if t == "text_url" {
			t = "text_link"
		} else if t == "strike" {
			t = "strikethrough"
		}
		item := models.MessageEntity{Type: models.MessageEntityType(t), Offset: ent.Offset, Length: ent.Length, URL: ent.URL, Language: ent.Language}
		if t == "text_mention" {
			if ent.UserID <= 0 {
				continue
			}
			item.User = &models.User{ID: ent.UserID}
			item.URL = ""
		}
		entities = append(entities, item)
	}
	return entities
}
