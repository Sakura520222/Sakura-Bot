// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package distribution

import "github.com/Sakura520222/Sakura-Bot/internal/mtproto"

func appendRichText(c, suffix Content) (Content, bool) {
	doc, err := mtproto.DecodeRichDocument(c.Rich)
	if err != nil {
		return c, false
	}
	spans := make([]mtproto.EntitySpan, 0, len(suffix.Entities))
	for _, e := range suffix.Entities {
		kind := string(e.Type)
		switch kind {
		case "text_link":
			kind = "text_url"
		case "strikethrough":
			kind = "strike"
		}
		span := mtproto.EntitySpan{Kind: kind, Offset: e.Offset, Length: e.Length, URL: e.URL, Language: e.Language}
		if e.User != nil {
			span.UserID = e.User.ID
		}
		spans = append(spans, span)
	}
	doc = mtproto.AppendRichDocumentText(doc, suffix.Text, spans)
	raw, err := mtproto.EncodeRichDocument(doc)
	if err != nil {
		return c, false
	}
	text, projected := mtproto.RichDocumentProjection(doc)
	c.Rich, c.Text, c.Entities = raw, text, BotAPIEntities(projected)
	return c, true
}
