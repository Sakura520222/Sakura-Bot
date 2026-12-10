// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mtproto

import (
	"bytes"
	"slices"
	"strings"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// EncodeRichDocument retains Telegram's block tree and media references in the
// durable forwarding queue.
func EncodeRichDocument(doc *tg.RichMessage) ([]byte, error) {
	var buf bin.Buffer
	if err := doc.Encode(&buf); err != nil {
		return nil, err
	}
	return buf.Buf, nil
}

func DecodeRichDocument(data []byte) (*tg.RichMessage, error) {
	var doc tg.RichMessage
	buf := bin.Buffer{Buf: data}
	if err := doc.Decode(&buf); err != nil {
		return nil, err
	}
	return &doc, nil
}

func AppendRichDocumentText(source *tg.RichMessage, text string, spans []EntitySpan) *tg.RichMessage {
	out := *source
	if strings.TrimSpace(text) != "" {
		added := buildExplicitRichMessage(text, spans, nil)
		out.Blocks = append(slices.Clone(source.Blocks), added.Blocks...)
	}
	return &out
}

// RichDocumentStructure omits refreshable media references and server-inferred
// auto-entity wrappers from the comparison.
func RichDocumentStructure(data []byte) []byte {
	doc, err := DecodeRichDocument(data)
	if err != nil {
		return data
	}
	blocks, _, _ := sanitizeInputPageBlocks(doc.Blocks, nil, false)
	out, err := EncodeRichDocument(&tg.RichMessage{Rtl: doc.Rtl, Blocks: blocks})
	if err != nil {
		return data
	}
	return out
}

func EqualRichDocuments(a, b []byte) bool {
	return bytes.Equal(RichDocumentStructure(a), RichDocumentStructure(b))
}

// RichDocumentProjection provides the readable text for filters and previews.
// Delivery still uses the original document, including non-text blocks.
func RichDocumentProjection(doc *tg.RichMessage) (string, []EntitySpan) {
	var text strings.Builder
	var spans []EntitySpan
	units := 0
	write := func(s string) {
		text.WriteString(s)
		units += UTF16Len(s)
	}
	var walkText func(tg.RichTextClass)
	walkText = func(node tg.RichTextClass) {
		switch v := node.(type) {
		case *tg.TextConcat:
			for _, child := range v.Texts {
				walkText(child)
			}
		case *tg.TextSpoiler:
			start := units
			walkText(v.Text)
			if units > start {
				spans = append(spans, EntitySpan{Kind: "spoiler", Offset: start, Length: units - start})
			}
		case *tg.TextCustomEmoji:
			write(v.Alt)
		case interface{ GetText() tg.RichTextClass }:
			walkText(v.GetText())
		case interface{ GetText() string }:
			write(v.GetText())
		}
	}
	var walkBlocks func([]tg.PageBlockClass)
	walkBlocks = func(blocks []tg.PageBlockClass) {
		for i, block := range blocks {
			if i != 0 {
				write("\n")
			}
			switch b := block.(type) {
			case *tg.PageBlockList:
				for i, item := range b.Items {
					if i != 0 {
						write("\n")
					}
					switch v := item.(type) {
					case *tg.PageListItemText:
						walkText(v.Text)
					case *tg.PageListItemBlocks:
						walkBlocks(v.Blocks)
					}
				}
			case *tg.PageBlockOrderedList:
				for i, item := range b.Items {
					if i != 0 {
						write("\n")
					}
					switch v := item.(type) {
					case *tg.PageListOrderedItemText:
						walkText(v.Text)
					case *tg.PageListOrderedItemBlocks:
						walkBlocks(v.Blocks)
					}
				}
			case *tg.PageBlockTable:
				walkText(b.Title)
				for _, row := range b.Rows {
					write("\n")
					for i, cell := range row.Cells {
						if i != 0 {
							write("\t")
						}
						walkText(cell.Text)
					}
				}
			case interface{ GetText() tg.RichTextClass }:
				walkText(b.GetText())
			case interface{ GetBlocks() []tg.PageBlockClass }:
				walkBlocks(b.GetBlocks())
			}
		}
	}
	walkBlocks(doc.Blocks)
	return text.String(), spans
}
