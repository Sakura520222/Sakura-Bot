// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package distribution

import (
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

type rewriteFormat struct {
	ID      int                      `json:"id"`
	Type    models.MessageEntityType `json:"type"`
	URL     string                   `json:"url,omitempty"`
	Fixed   bool                     `json:"fixed,omitempty"`
	literal string
	spans   []models.MessageEntity
}

type rewriteText struct {
	Source  string          `json:"untrusted_source"`
	Formats []rewriteFormat `json:"source_formats,omitempty"`
	prefix  string
	valid   bool
}

// RewriteInput puts the source text and formatting in the same untrusted JSON
// message. The output markers carry the original Telegram entities by ID.
func RewriteInput(source Content) ([]byte, bool) {
	doc := markRewriteText(source)
	if !doc.valid {
		return nil, false
	}
	data, err := json.Marshal(doc)
	return data, err == nil
}

func fixedRewriteEntity(kind models.MessageEntityType) bool {
	switch kind {
	case "bold", "italic", "underline", "strikethrough", "blockquote", "expandable_blockquote", "text_link":
		return false
	default:
		// Spoilers, code and identity-bearing entities are restored verbatim.
		return true
	}
}

func (d rewriteText) marker(id int, end bool) string {
	if end {
		return d.prefix + "/" + strconv.Itoa(id) + "⟧"
	}
	return d.prefix + strconv.Itoa(id) + "⟧"
}

func markRewriteText(source Content) rewriteText {
	doc := rewriteText{Source: source.Text, valid: true}
	if len(source.Entities) == 0 {
		return doc
	}
	if !ValidTextEntities(source.Text, source.Entities) {
		return rewriteText{}
	}
	doc.prefix = "⟦"
	for strings.Contains(source.Text, doc.prefix) {
		doc.prefix += "⟦"
	}

	bounds := make(map[int]int, len(source.Text)+1)
	units := 0
	for offset, ch := range source.Text {
		bounds[units] = offset
		units += utf16.RuneLen(ch)
	}
	bounds[units] = len(source.Text)
	entities := slices.Clone(source.Entities)
	// A fixed span must precede other entities on the very same substring.
	slices.SortStableFunc(entities, func(a, b models.MessageEntity) int {
		order := cmp.Or(cmp.Compare(a.Offset, b.Offset), cmp.Compare(b.Length, a.Length))
		if order != 0 || fixedRewriteEntity(a.Type) == fixedRewriteEntity(b.Type) {
			return order
		}
		if fixedRewriteEntity(a.Type) {
			return -1
		}
		return 1
	})

	type markerEvent struct {
		at, remove, id int
		marker         string
		end            bool
	}
	events := make([]markerEvent, 0, 2*len(entities))
	fixed := -1
	for _, e := range entities {
		end := e.Offset + e.Length
		if fixed >= 0 {
			protected := &doc.Formats[fixed]
			outer := protected.spans[0]
			if e.Offset < outer.Offset+outer.Length {
				if end > outer.Offset+outer.Length {
					return rewriteText{}
				}
				protected.spans = append(protected.spans, e)
				continue
			}
		}
		id := len(doc.Formats) + 1
		format := rewriteFormat{ID: id, Type: e.Type, URL: e.URL, Fixed: fixedRewriteEntity(e.Type), spans: []models.MessageEntity{e}}
		start, stop := bounds[e.Offset], bounds[end]
		event := markerEvent{at: start, id: id, marker: doc.marker(id, false)}
		if format.Fixed {
			format.literal = source.Text[start:stop]
			event.remove = stop - start
			fixed = len(doc.Formats)
		} else {
			events = append(events, markerEvent{at: stop, id: id, marker: doc.marker(id, true), end: true})
		}
		events = append(events, event)
		doc.Formats = append(doc.Formats, format)
	}
	slices.SortStableFunc(events, func(a, b markerEvent) int {
		if a.at != b.at {
			return cmp.Compare(a.at, b.at)
		}
		if a.end && b.end {
			return cmp.Compare(b.id, a.id)
		}
		if !a.end && !b.end {
			return cmp.Compare(a.id, b.id)
		}
		if a.end {
			return -1
		}
		return 1
	})
	var marked strings.Builder
	pos := 0
	for _, event := range events {
		if event.at < pos {
			// A format crosses the boundary of a verbatim span.
			return rewriteText{}
		}
		marked.WriteString(source.Text[pos:event.at])
		marked.WriteString(event.marker)
		pos = event.at + event.remove
	}
	marked.WriteString(source.Text[pos:])
	doc.Source = marked.String()
	if _, _, ok := doc.restore(doc.Source); !ok {
		return rewriteText{}
	}
	return doc
}

func (d rewriteText) restore(output string) (string, []models.MessageEntity, bool) {
	var text strings.Builder
	entities := make([]models.MessageEntity, 0, len(d.Formats))
	opens := make([]int, len(d.Formats))
	stack := make([]int, 0)
	for i := range opens {
		opens[i] = -1
	}
	units := 0
	for {
		plain, rest, hasMarker := strings.Cut(output, d.prefix)
		text.WriteString(plain)
		units += utf16Length(plain)
		if !hasMarker {
			break
		}
		value, tail, ok := strings.Cut(rest, "⟧")
		number, closing := strings.CutPrefix(value, "/")
		id, err := strconv.Atoi(number)
		if !ok || err != nil || id < 1 || id > len(d.Formats) || strconv.Itoa(id) != number {
			return "", nil, false
		}
		i := id - 1
		format := d.Formats[i]
		switch {
		case format.Fixed && !closing && opens[i] == -1:
			shift := units - format.spans[0].Offset
			for _, span := range format.spans {
				span.Offset += shift
				entities = append(entities, span)
			}
			text.WriteString(format.literal)
			units += format.spans[0].Length
			opens[i] = -2
		case !format.Fixed && !closing && opens[i] == -1:
			opens[i] = units
			stack = append(stack, i)
		case !format.Fixed && closing && len(stack) > 0 && stack[len(stack)-1] == i && opens[i] < units:
			span := format.spans[0]
			span.Offset, span.Length = opens[i], units-opens[i]
			entities = append(entities, span)
			opens[i] = -2
			stack = stack[:len(stack)-1]
		default:
			return "", nil, false
		}
		output = tail
	}
	for _, start := range opens {
		if start != -2 {
			return "", nil, false
		}
	}
	slices.SortStableFunc(entities, func(a, b models.MessageEntity) int {
		return cmp.Or(cmp.Compare(a.Offset, b.Offset), cmp.Compare(b.Length, a.Length))
	})
	return text.String(), entities, true
}

const readyRichRewrite = "ready_rich"

type savedRewriteText struct {
	Text     string                 `json:"text"`
	Entities []models.MessageEntity `json:"entities,omitempty"`
}

func formatRewrite(source Content, output string) Content {
	c := source
	output = strings.TrimSpace(output)
	if output == "" {
		c.Text, c.Entities = "", nil
		return c
	}
	if len(source.Entities) == 0 {
		text, spans := mtproto.ParseMarkdownSpans(output)
		c.Text, c.Entities = text, BotAPIEntities(spans)
		return c
	}
	doc := markRewriteText(source)
	if doc.valid {
		if text, entities, ok := doc.restore(output); ok && ValidTextEntities(text, entities) {
			c.Text, c.Entities = text, entities
		}
	}
	// An incomplete marker response must never expose a spoiler or drop a link.
	return c
}

func saveRewriteText(c Content) (state, output string) {
	if len(c.Entities) == 0 {
		return "ready", c.Text
	}
	data, _ := json.Marshal(savedRewriteText{Text: c.Text, Entities: c.Entities})
	return readyRichRewrite, string(data)
}

func readRewriteText(source Content, state, stored string) (Content, bool) {
	if state == "ready" {
		if len(source.Entities) == 0 {
			source.Text = stored
		}
		return source, source.fitsText(source.Text)
	}
	var output savedRewriteText
	if err := json.Unmarshal([]byte(stored), &output); err != nil || !source.fitsText(output.Text) ||
		strings.TrimSpace(output.Text) == "" || !ValidTextEntities(output.Text, output.Entities) {
		return Content{}, false
	}
	source.Text, source.Entities = output.Text, output.Entities
	return source, true
}
