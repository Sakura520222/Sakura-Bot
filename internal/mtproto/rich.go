// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mtproto

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/telegram/richtext"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func (c *Client) inputRichMessage(ctx context.Context, text string, opts SendOptions) tg.InputRichMessageClass {
	if opts.SourceRich != nil {
		return c.appendRichFooter(ctx, *opts.SourceRich, text)
	}
	if len(opts.Entities) != 0 {
		return c.explicitRichMessage(ctx, text, opts.Entities)
	}
	switch strings.ToLower(strings.TrimSpace(opts.ParseMode)) {
	case "markdown", "md":
		return &tg.InputRichMessageMarkdown{Markdown: richtext.Markdown(text)}
	case "html":
		// Legacy HTML strings use literal newlines. Converting them locally
		// preserves the card layout without HTML whitespace normalization.
		plain, spans := ParseHTMLSpans(text)
		return c.explicitRichMessage(ctx, plain, spans)
	default:
		return plainRichMessage(text)
	}
}

func (c *Client) appendRichFooter(ctx context.Context, source tg.RichMessage, footer string) *tg.InputRichMessage {
	var resolveUser func(int64) (tg.InputUserClass, error)
	if peers := c.Peers(); peers != nil {
		resolveUser = func(id int64) (tg.InputUserClass, error) {
			return peers.ResolveInputUser(ctx, nil, id)
		}
	}
	blocks, users, hadAuto := sanitizeInputPageBlocks(source.Blocks, resolveUser, true)
	out := &tg.InputRichMessage{Rtl: source.Rtl, Noautolink: !hadAuto, Blocks: blocks, Users: users}
	for _, class := range source.Photos {
		if photo, ok := class.(*tg.Photo); ok && photo != nil {
			out.Photos = append(out.Photos, &tg.InputPhoto{
				ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference,
			})
		}
	}
	for _, class := range source.Documents {
		if document, ok := class.(*tg.Document); ok && document != nil {
			out.Documents = append(out.Documents, &tg.InputDocument{
				ID: document.ID, AccessHash: document.AccessHash, FileReference: document.FileReference,
			})
		}
	}
	if strings.TrimSpace(footer) != "" {
		plain, spans := ParseMarkdownSpans(footer)
		added := c.explicitRichMessage(ctx, plain, spans)
		out.Blocks = append(out.Blocks, added.Blocks...)
		out.Users = append(out.Users, added.Users...)
	}
	return out
}

func plainRichMessage(text string) *tg.InputRichMessage {
	return &tg.InputRichMessage{Blocks: []tg.PageBlockClass{&tg.PageBlockParagraph{Text: &tg.TextPlain{Text: text}}}}
}

func isRichMarkupMode(opts SendOptions) bool {
	if opts.SourceRich != nil || len(opts.Entities) != 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(opts.ParseMode)) {
	case "markdown", "md", "html":
		return true
	}
	return false
}

func isRichFormattingError(err error) bool {
	return tgerr.Is(err, "RICH_MESSAGE_INVALID", "RICH_TEXT_INVALID", "RICH_MESSAGE_PARSE_FAILED",
		"RICH_MESSAGE_MARKDOWN_INVALID", "RICH_MESSAGE_HTML_INVALID", "MESSAGE_EMPTY")
}

func (c *Client) richMarkupFallback(ctx context.Context, text, mode string) *tg.InputRichMessage {
	var plain string
	var spans []EntitySpan
	if strings.EqualFold(strings.TrimSpace(mode), "html") {
		plain, spans = ParseHTMLSpans(text)
	} else {
		plain, spans = ParseMarkdownSpans(text)
	}
	if slices.ContainsFunc(spans, func(span EntitySpan) bool { return span.Kind == "spoiler" }) {
		return c.explicitRichMessage(ctx, plain, spans)
	}
	return plainRichMessage(plain)
}

// Explicit spans are counted in UTF-16 even though the native rich text nodes
// store strings. Ignore invalid spans rather than slicing through a surrogate.
func (c *Client) explicitRichMessage(ctx context.Context, text string, spans []EntitySpan) *tg.InputRichMessage {
	return buildExplicitRichMessage(text, spans, func(id int64) (tg.InputUserClass, error) {
		return c.Peers().ResolveInputUser(ctx, nil, id)
	})
}

func buildExplicitRichMessage(text string, spans []EntitySpan, resolveUser func(int64) (tg.InputUserClass, error)) *tg.InputRichMessage {
	byteAt := map[int]int{0: 0}
	units := 0
	for start, char := range text {
		byteAt[units] = start
		units++
		if char > 0xffff {
			units++
		}
	}
	byteAt[units] = len(text)
	points := []int{0, units}
	valid := make([]EntitySpan, 0, len(spans))
	for _, span := range spans {
		if span.Offset < 0 || span.Offset > units || span.Length <= 0 || span.Length > units-span.Offset {
			continue
		}
		end := span.Offset + span.Length
		_, startOK := byteAt[span.Offset]
		_, endOK := byteAt[end]
		if startOK && endOK {
			points = append(points, span.Offset, end)
			valid = append(valid, span)
		}
	}
	slices.Sort(points)
	points = slices.Compact(points)
	message := &tg.InputRichMessage{}
	users := make(map[int64]tg.InputUserClass)
	appendBlock := func(kind, language string, fragments []tg.RichTextClass) {
		if len(fragments) == 0 {
			return
		}
		formatted := fragments[0]
		if len(fragments) > 1 {
			formatted = &tg.TextConcat{Texts: fragments}
		}
		switch kind {
		case "pre":
			message.Blocks = append(message.Blocks, &tg.PageBlockPreformatted{Text: formatted, Language: language})
		case "blockquote":
			message.Blocks = append(message.Blocks, &tg.PageBlockBlockquote{Text: formatted, Caption: &tg.TextEmpty{}})
		default:
			message.Blocks = append(message.Blocks, &tg.PageBlockParagraph{Text: formatted})
		}
	}
	var fragments []tg.RichTextClass
	blockKind, blockLanguage := "", ""
	for i := 1; i < len(points); i++ {
		start, end := points[i-1], points[i]
		part := text[byteAt[start]:byteAt[end]]
		var node tg.RichTextClass = &tg.TextPlain{Text: part}
		kind, language := "", ""
		for _, span := range valid {
			if span.Offset > start || span.Offset+span.Length < end {
				continue
			}
			switch span.Kind {
			case "bold":
				node = &tg.TextBold{Text: node}
			case "italic":
				node = &tg.TextItalic{Text: node}
			case "underline":
				node = &tg.TextUnderline{Text: node}
			case "strike":
				node = &tg.TextStrike{Text: node}
			case "spoiler":
				node = &tg.TextSpoiler{Text: node}
			case "code":
				node = &tg.TextFixed{Text: node}
			case "text_url":
				node = &tg.TextURL{Text: node, URL: span.URL}
			case "url":
				node = &tg.TextURL{Text: node, URL: text[byteAt[span.Offset]:byteAt[span.Offset+span.Length]]}
			case "mention":
				node = &tg.TextURL{Text: node, URL: "https://t.me/" + strings.TrimPrefix(text[byteAt[span.Offset]:byteAt[span.Offset+span.Length]], "@")}
			case "text_mention":
				if _, known := users[span.UserID]; !known && resolveUser != nil {
					user, err := resolveUser(span.UserID)
					if err == nil && user != nil {
						users[span.UserID] = user
						message.Users = append(message.Users, user)
					}
				}
				if users[span.UserID] != nil {
					node = &tg.TextMentionName{Text: node, UserID: span.UserID}
				} else if resolveUser == nil && span.UserID > 0 {
					node = &tg.TextURL{Text: node, URL: "tg://user?id=" + strconv.FormatInt(span.UserID, 10)}
				}
			case "pre", "blockquote":
				kind, language = span.Kind, span.Language
			}
		}
		if kind != blockKind || language != blockLanguage {
			appendBlock(blockKind, blockLanguage, fragments)
			fragments = nil
			blockKind, blockLanguage = kind, language
		}
		fragments = append(fragments, node)
	}
	appendBlock(blockKind, blockLanguage, fragments)
	if len(message.Blocks) == 0 {
		return plainRichMessage(text)
	}
	return message
}
