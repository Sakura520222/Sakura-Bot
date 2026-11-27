// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/go-telegram/bot/models"
)

// TextReplacement uses Go regular expression and capture expansion syntax.
type TextReplacement struct {
	Pattern     string `json:"pattern"`
	Replacement string `json:"replacement"`
}

func (f *RuleFilters) changesOutput() bool {
	return f != nil && (len(f.Replacements) != 0 || f.Footer != "" || f.SourceLink)
}

func compileReplacements(mode string, f *RuleFilters) ([]*regexp.Regexp, error) {
	if !f.changesOutput() {
		return nil, nil
	}
	if mode == "native" || len(f.Replacements) > maxFilterEntries ||
		!utf8.ValidString(f.Footer) || utf8.RuneCountInString(f.Footer) > 1024 {
		return nil, ErrRuleFilters
	}
	patterns := make([]*regexp.Regexp, 0, len(f.Replacements))
	for _, edit := range f.Replacements {
		if !validFilterEntries([]string{edit.Pattern}) || len(edit.Replacement) > 1024 || !utf8.ValidString(edit.Replacement) {
			return nil, ErrRuleFilters
		}
		pattern, err := regexp.Compile(edit.Pattern)
		if err != nil {
			return nil, ErrRuleFilters
		}
		patterns = append(patterns, pattern)
	}
	return patterns, nil
}

// PrepareOutput applies the deterministic publication policy after any model
// rewrite. The delivery blacklist evaluates the same text that will be sent.
func (b *Batch) PrepareOutput() Outcome {
	if len(b.Items) == 0 || b.Items[0].Deleted || !b.Rule.Filters.changesOutput() {
		return b.FilterOutput()
	}
	patterns, err := compileReplacements(b.Rule.Mode, b.Rule.Filters)
	if err != nil {
		return Outcome{Status: "blocked", Code: "filter_invalid"}
	}
	if reason := b.transformOutput(patterns); reason != "" {
		return Outcome{Status: "blocked", Code: reason}
	}
	return b.FilterOutput()
}

func supportsPublicationText(kind string) bool {
	switch kind {
	case "text", "photo", "video", "document", "audio", "animation", "voice":
		return true
	default:
		return false
	}
}

func (b Batch) footerIndex() int {
	if len(b.Items) == 1 {
		m := b.Items[0]
		if supportsPublicationText(m.Desired.Kind) && (m.Album == "" || b.Publish || m.Applied.FooterAnchor) {
			return 0
		}
		return -1
	}
	first := -1
	for i, m := range b.Items {
		if !supportsPublicationText(m.Desired.Kind) {
			continue
		}
		if strings.TrimSpace(m.Desired.Text) != "" {
			return i
		}
		if first < 0 {
			first = i
		}
	}
	return first
}

func (b *Batch) transformOutput(patterns []*regexp.Regexp) string {
	f := b.Rule.Filters
	footer := strings.TrimSpace(f.Footer)
	anchor := -1
	if footer != "" || f.SourceLink {
		anchor = b.footerIndex()
	}
	items := slices.Clone(b.Items)
	changed := false
	for i, m := range items {
		c := m.Desired
		if !supportsPublicationText(c.Kind) {
			continue
		}
		for j, pattern := range patterns {
			var fits bool
			c, fits = replaceStyledText(c, pattern, f.Replacements[j].Replacement)
			if !fits {
				return "transform_too_long"
			}
		}
		if i == anchor {
			if c.Text != "" {
				c.Text += "\n\n"
			}
			c.Text += footer
			if f.SourceLink {
				link := sourcePostLink(b.Rule, m.SourceID)
				if link == "" {
					return "transform_source_missing"
				}
				if footer != "" {
					c.Text += "\n"
				}
				c.Entities = append(slices.Clone(c.Entities), models.MessageEntity{
					Type: "url", Offset: utf16Length(c.Text), Length: len(link),
				})
				c.Text += link
			}
			c.FooterAnchor = m.Album != ""
		}
		if c.Kind == "text" && strings.TrimSpace(c.Text) == "" {
			return "transform_empty"
		}
		if !c.fitsText(c.Text) {
			return "transform_too_long"
		}
		if !ValidTextEntities(c.Text, c.Entities) {
			return "transform_entities"
		}
		changed = changed || c.Text != m.Desired.Text || !slices.Equal(c.Entities, m.Desired.Entities)
		items[i].Desired = c
	}
	b.Items, b.OutputTransformed = items, changed
	return ""
}

func sourcePostLink(r Rule, id int64) string {
	if id <= 0 {
		return ""
	}
	message := "/" + strconv.FormatInt(id, 10)
	if r.External != nil {
		if name := PublicChannelUsername(r.External.Username); name != "" {
			return "https://t.me/" + name + message
		}
		return ""
	}
	raw, _, err := tenant.ChannelIDs(strconv.FormatInt(r.SourceChat, 10))
	if err != nil {
		return ""
	}
	return "https://t.me/c/" + raw + message
}

type textEdit struct {
	start, end, delta int
}

func replaceStyledText(c Content, pattern *regexp.Regexp, replacement string) (Content, bool) {
	if c.Text == "" {
		return c, true
	}
	matches := pattern.FindAllStringSubmatchIndex(c.Text, -1)
	if len(matches) == 0 {
		return c, true
	}
	const maxBytes = 4 * 4096
	text := make([]byte, 0, len(c.Text))
	edits := make([]textEdit, 0, len(matches))
	var sourceBytes, sourceUnits int
	for _, match := range matches {
		start, end := match[0], match[1]
		prefix := c.Text[sourceBytes:start]
		text = append(text, prefix...)
		before := len(text)
		text = pattern.ExpandString(text, replacement, c.Text, match)
		if len(text) > maxBytes {
			return c, false
		}
		oldText := c.Text[start:end]
		newText := string(text[before:])
		startUnits := sourceUnits + utf16Length(prefix)
		endUnits := startUnits + utf16Length(oldText)
		if newText != oldText {
			edits = append(edits, textEdit{startUnits, endUnits, utf16Length(newText) - (endUnits - startUnits)})
		}
		sourceBytes, sourceUnits = end, endUnits
	}
	if len(edits) == 0 {
		return c, true
	}
	text = append(text, c.Text[sourceBytes:]...)
	if len(text) > maxBytes {
		return c, false
	}
	var entities []models.MessageEntity
	for _, entity := range c.Entities {
		if moved, keep := moveReplacedEntity(entity, edits); keep {
			entities = append(entities, moved)
		}
	}
	c.Text, c.Entities = string(text), entities
	return c, true
}

func moveReplacedEntity(entity models.MessageEntity, edits []textEdit) (models.MessageEntity, bool) {
	start, end := entity.Offset, entity.Offset+entity.Length
	for _, edit := range edits {
		switch {
		case edit.end <= start:
			entity.Offset += edit.delta
		case edit.start >= end:
			return entity, entity.Length > 0
		case edit.start >= start && edit.end <= end && formattingEntity(entity.Type):
			entity.Length += edit.delta
		default:
			return entity, false
		}
	}
	return entity, entity.Length > 0
}

func formattingEntity(kind models.MessageEntityType) bool {
	switch kind {
	case "bold", "italic", "underline", "strikethrough", "spoiler", "code", "pre", "blockquote", "expandable_blockquote":
		return true
	default:
		return false
	}
}

func utf16Length(text string) int {
	n := 0
	for _, ch := range text {
		n += utf16.RuneLen(ch)
	}
	return n
}
