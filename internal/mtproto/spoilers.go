// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mtproto

import (
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/gotd/td/tg"
)

// MessageRichContent returns the full native document when Telegram supplied it.
func MessageRichContent(msg *IncomingMessage) *tg.RichMessage {
	if msg == nil {
		return nil
	}
	message, ok := msg.Raw.(*tg.Message)
	if !ok || message == nil {
		return nil
	}
	rich, ok := message.GetRichMessage()
	if !ok || rich.Part || len(rich.Blocks) == 0 {
		return nil
	}
	return &rich
}

// MarkdownSpoilers carries source spoiler metadata into a text-only prompt.
// Entity offsets are UTF-16 and must not split a supplementary character.
func MarkdownSpoilers(text string, spans []EntitySpan) string {
	type interval struct{ start, end int }
	var ranges []interval
	offsets := make(map[int]int)
	if !slices.ContainsFunc(spans, func(span EntitySpan) bool { return span.Kind == "spoiler" }) {
		return text
	}
	units := 0
	for offset, r := range text {
		offsets[units] = offset
		units += utf16.RuneLen(r)
	}
	offsets[units] = len(text)
	for _, span := range spans {
		if span.Kind != "spoiler" || span.Offset < 0 || span.Offset > units ||
			span.Length < 1 || span.Length > units-span.Offset {
			continue
		}
		start, startOK := offsets[span.Offset]
		end, endOK := offsets[span.Offset+span.Length]
		if startOK && endOK {
			ranges = append(ranges, interval{start, end})
		}
	}
	if len(ranges) == 0 {
		return text
	}
	slices.SortFunc(ranges, func(a, b interval) int { return a.start - b.start })
	var result strings.Builder
	last := 0
	for i := 0; i < len(ranges); i++ {
		span := ranges[i]
		for i+1 < len(ranges) && ranges[i+1].start <= span.end {
			i++
			span.end = max(span.end, ranges[i].end)
		}
		result.WriteString(text[last:span.start])
		result.WriteString("||")
		result.WriteString(text[span.start:span.end])
		result.WriteString("||")
		last = span.end
	}
	result.WriteString(text[last:])
	return result.String()
}
