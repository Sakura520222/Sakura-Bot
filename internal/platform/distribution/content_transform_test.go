// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
)

func TestPrepareOutputAdjustsUTF16AndUsesFinalBlacklist(t *testing.T) {
	rule := Rule{Mode: "copy", External: &ExternalSource{Username: "public_fixture"}, Filters: &RuleFilters{
		Replacements: []TextReplacement{{Pattern: `A(\d+)`, Replacement: "$1 年"}, {Pattern: "token", Replacement: "ok"}},
		Footer:       "发布说明",
		SourceLink:   true,
	}}
	m := Mapping{SourceID: 81, Desired: Content{Kind: "text", Text: "😀 A42 token link", Entities: []models.MessageEntity{
		{Type: "bold", Offset: 3, Length: 3},
		{Type: "text_link", Offset: 7, Length: 5, URL: "https://replaced.invalid"},
		{Type: "text_link", Offset: 13, Length: 4, URL: "https://preserved.invalid"},
	}}}
	batch := Batch{Rule: rule, Items: []Mapping{m}, Publish: true}
	if out := batch.PrepareOutput(); out.Status != "" {
		t.Fatalf("publication blocked: %+v", out)
	}
	got := batch.Items[0].Desired
	want := "😀 42 年 ok link\n\n发布说明\nhttps://t.me/public_fixture/81"
	if !batch.OutputTransformed || got.Text != want || !ValidTextEntities(got.Text, got.Entities) || len(got.Entities) != 3 {
		t.Fatalf("unexpected transformed publication: %+v", got)
	}
	if a, b, link := got.Entities[0], got.Entities[1], got.Entities[2]; a.Offset != 3 || a.Length != 4 ||
		b.Offset != 11 || b.URL != "https://preserved.invalid" || link.Offset != 22 || link.Type != "url" {
		t.Fatalf("unexpected entity positions: %+v", got.Entities)
	}
	if m.Desired.Text != "😀 A42 token link" || m.Desired.Entities[0].Length != 3 {
		t.Fatal("treatment mutated the source")
	}
	rule.Filters.OutputBlacklist = []string{"发布说明"}
	filtered := Batch{Rule: rule, Items: []Mapping{m}, Publish: true}
	if out := filtered.PrepareOutput(); out.Code != "filter_output" {
		t.Fatalf("blacklist did not see footer: %+v", out)
	}
}

func TestPrepareOutputAlbumFooterStaysWithItsCaption(t *testing.T) {
	rule := Rule{Mode: "copy", SourceChat: -1001234567890, Filters: &RuleFilters{Footer: "Album footer", SourceLink: true}}
	first := Mapping{SourceID: 23, Album: "album", Desired: Content{Kind: "photo"}}
	second := Mapping{SourceID: 24, Album: "album", Desired: Content{Kind: "video", Text: "Caption"}}
	batch := Batch{Rule: rule, Items: []Mapping{first, second}, Publish: true}
	if out := batch.PrepareOutput(); out.Status != "" {
		t.Fatalf("album blocked: %+v", out)
	}
	if batch.Items[0].Desired.Text != "" || batch.Items[1].Desired.Text != "Caption\n\nAlbum footer\nhttps://t.me/c/1234567890/24" ||
		!batch.Items[1].Desired.FooterAnchor {
		t.Fatalf("unexpected album footer: %+v", batch.Items)
	}
	second.Applied = batch.Items[1].Desired
	second.Desired.Text = "Edited caption"
	edited := Batch{Rule: rule, Items: []Mapping{second}}
	if out := edited.PrepareOutput(); out.Status != "" || !strings.HasPrefix(edited.Items[0].Desired.Text, "Edited caption\n\nAlbum footer") {
		t.Fatalf("edited album lost its footer: %+v %+v", edited, out)
	}
	first.Desired.Text = "Another caption"
	nonAnchor := Batch{Rule: rule, Items: []Mapping{first}}
	if out := nonAnchor.PrepareOutput(); out.Status != "" || nonAnchor.Items[0].Desired.Text != first.Desired.Text {
		t.Fatalf("another album item acquired a footer: %+v %+v", nonAnchor, out)
	}
}

func TestPreviewSharesSmartTreatmentAndRejectsUnpublishableOutput(t *testing.T) {
	rule := Rule{Mode: "smart", Filters: &RuleFilters{Replacements: []TextReplacement{{Pattern: "draft", Replacement: "approved"}}, Footer: "Footer"}}
	sample := FilterSample{Text: "Source", Kind: "text"}
	if got, err := PreviewFilters(rule, []FilterSample{sample}); err != nil || got.Result != "awaiting_output" {
		t.Fatalf("smart preview without model sample: %+v, %v", got, err)
	}
	out := " draft "
	sample.OutputText = &out
	if got, err := PreviewFilters(rule, []FilterSample{sample}); err != nil || len(got.Output) != 1 || got.Output[0] != "approved\n\nFooter" {
		t.Fatalf("smart preview did not produce final body: %+v, %v", got, err)
	}
	rule.Mode = "native"
	if _, err := PreviewFilters(rule, []FilterSample{{Kind: "text", Text: "Source"}}); !errors.Is(err, ErrRuleFilters) {
		t.Fatalf("native mode accepted rewriting: %v", err)
	}
	rule.Mode = "copy"
	if got, err := PreviewFilters(rule, []FilterSample{{Kind: "photo", Text: strings.Repeat("a", 1024)}}); err != nil || got.Reason != "transform_too_long" {
		t.Fatalf("preview accepted excessive caption: %+v, %v", got, err)
	}
}
