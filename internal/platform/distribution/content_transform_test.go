// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf16"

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

func TestPrepareOutputRendersChannelFooterTemplates(t *testing.T) {
	const source = "https://t.me/hiragara_leaks/81"
	const nahida = "[Source]({source_link}) @{target_channel} 🌸[助推](https://t.me/boost/Nahida_Leak)\n[Ciallo～Firefly](https://t.me/FireflyLeak) | [DM/私信](https://t.me/xilian_and_ailixiya_bot)  | [助手BOT](https://t.me/NahidaQABot) | [投稿](https://t.me/NahidaQABot?start=submit)"
	const firefly = "[Source]({source_link}) @{target_channel} 🌸[助推](https://t.me/boost/FireflyLeak)\n[Ciallo～Nahida](https://t.me/Nahida_Leak) | [DM/私信](https://t.me/xilian_and_ailixiya_bot)  | [助手BOT](https://t.me/NahidaQABot) | [投稿](https://t.me/NahidaQABot?start=submit)"
	const zzz = "[Source]({source_link}) @{target_channel}\n\n[Ciallo～Firefly](https://t.me/FireflyLeak) | [Ciallo~Nahida](https://t.me/Nahida_Leak) | [助手BOT](https://t.me/NahidaQABot) | [投稿](https://t.me/NahidaQABot?start=submit)"
	for _, tc := range []struct {
		name, username, template, heading string
		links                             map[string]string
	}{
		{"Nahida", "Nahida_Leak", nahida, "Source @Nahida_Leak 🌸助推\nCiallo～Firefly", map[string]string{
			"助推": "https://t.me/boost/Nahida_Leak", "Ciallo～Firefly": "https://t.me/FireflyLeak", "DM/私信": "https://t.me/xilian_and_ailixiya_bot",
		}},
		{"Firefly", "FireflyLeak", firefly, "Source @FireflyLeak 🌸助推\nCiallo～Nahida", map[string]string{
			"助推": "https://t.me/boost/FireflyLeak", "Ciallo～Nahida": "https://t.me/Nahida_Leak", "DM/私信": "https://t.me/xilian_and_ailixiya_bot",
		}},
		{"ZZZ", "ZZZ_Leak", zzz, "Source @ZZZ_Leak\n\nCiallo～Firefly", map[string]string{
			"Ciallo～Firefly": "https://t.me/FireflyLeak", "Ciallo~Nahida": "https://t.me/Nahida_Leak",
		}},
		{"Nahida footer on a different destination", "Firefly520423", nahida, "Source @Firefly520423 🌸助推\nCiallo～Firefly", map[string]string{
			"助推": "https://t.me/boost/Nahida_Leak", "Ciallo～Firefly": "https://t.me/FireflyLeak", "DM/私信": "https://t.me/xilian_and_ailixiya_bot",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := Rule{Mode: "copy", External: &ExternalSource{Username: "hiragara_leaks"}, TargetUsername: tc.username,
				Filters: &RuleFilters{Footer: tc.template, SourceLink: true}}
			original := models.MessageEntity{Type: "spoiler", Offset: 3, Length: 2}
			item := Mapping{SourceID: 81, Desired: Content{Kind: "photo", Text: "🌸 剧透", Entities: []models.MessageEntity{original}}}
			batch := Batch{Rule: rule, Items: []Mapping{item}, Publish: true}
			if outcome := batch.PrepareOutput(); outcome.Status != "" {
				t.Fatalf("template blocked: %+v", outcome)
			}
			out := batch.Items[0].Desired
			if !strings.HasPrefix(out.Text, item.Desired.Text+"\n\n"+tc.heading) || strings.Contains(out.Text, source) ||
				len(out.Entities) == 0 || !ValidTextEntities(out.Text, out.Entities) || !reflect.DeepEqual(out.Entities[0], original) {
				t.Fatalf("unexpected footer or source entity: %+v", out)
			}
			utf := utf16.Encode([]rune(out.Text))
			links := map[string]string{}
			for _, e := range out.Entities[1:] {
				if e.Type == "text_link" {
					links[string(utf16.Decode(utf[e.Offset:e.Offset+e.Length]))] = e.URL
				}
			}
			tc.links["Source"], tc.links["助手BOT"], tc.links["投稿"] = source, "https://t.me/NahidaQABot", "https://t.me/NahidaQABot?start=submit"
			tc.links["@"+tc.username] = "https://t.me/" + tc.username
			if !reflect.DeepEqual(links, tc.links) {
				t.Fatalf("got footer links %v, want %v", links, tc.links)
			}
		})
	}
}

func TestFooterPreviewExpandsMetadataAsText(t *testing.T) {
	rule := Rule{Mode: "copy", SourceChat: -1001234567890, TargetTitle: "🚀 **内部** $1 {source_link}",
		Filters: &RuleFilters{Footer: "[Source]({source_link}) [@{target_channel}](https://t.me/help)"}}
	sample := FilterSample{Kind: "text", Text: "Post", MessageID: 23}
	got, err := PreviewFilters(rule, []FilterSample{sample})
	if err != nil || got.Result != "allowed" || len(got.Output) != 1 || got.Output[0] != "Post\n\nSource 🚀 **内部** $1 {source_link}" ||
		len(got.OutputEntities) != 1 || len(got.OutputEntities[0]) != 2 || !ValidTextEntities(got.Output[0], got.OutputEntities[0]) ||
		got.OutputEntities[0][0].URL != "https://t.me/c/1234567890/23" || got.OutputEntities[0][1].URL != "https://t.me/help" {
		t.Fatalf("metadata expanded incorrectly: %+v, %v", got, err)
	}
	rule.Filters.Footer = "[Invalid](file:///tmp/fixture)"
	if _, err := PreviewFilters(rule, []FilterSample{sample}); !errors.Is(err, ErrRuleFilters) {
		t.Fatalf("unsupported footer link accepted: %v", err)
	}
}

func TestFooterOnlyLinksUnlinkedTargetMentions(t *testing.T) {
	rule := Rule{Mode: "copy", TargetUsername: "FireflyMC", SourceTitle: "🚀 来源", Filters: &RuleFilters{
		Footer: "{source_title} **@{target_channel}** [@{target_channel}](https://t.me/custom) `@{target_channel}`",
	}}
	preview, err := PreviewFilters(rule, []FilterSample{{Kind: "text", Text: "原帖", MessageID: 1}})
	if err != nil || preview.Result != "allowed" {
		t.Fatalf("footer preview failed: %+v %v", preview, err)
	}
	text := preview.Output[0]
	const want = "原帖\n\n🚀 来源 @FireflyMC @FireflyMC @FireflyMC"
	if text != want || !ValidTextEntities(text, preview.OutputEntities[0]) {
		t.Fatalf("incorrect target labels or spans: %+v", preview)
	}
	links := map[string]int{}
	for _, e := range preview.OutputEntities[0] {
		if e.Type == "text_link" {
			links[e.URL] = e.Offset
		}
	}
	offset := utf16Length("原帖\n\n🚀 来源 ")
	if len(links) != 2 || links["https://t.me/FireflyMC"] != offset ||
		links["https://t.me/custom"] != offset+utf16Length("@FireflyMC ") {
		t.Fatalf("incorrect link entities: %+v", preview.OutputEntities[0])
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
