// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import "testing"

func TestFilterPreviewMatchesGroupedSourceAndSmartOutput(t *testing.T) {
	filters := &RuleFilters{OriginalOnly: true, Keywords: []string{"release"}, Patterns: []string{`v\d+`},
		MediaKinds: []string{"photo"}, MaxMediaBytes: 200, OutputBlacklist: []string{"unreviewed"}}
	rewrite := "unreviewed output"
	samples := []FilterSample{{Text: "Release v2", Kind: "photo", Size: 100}, {Kind: "photo", Size: 95}}
	got, err := PreviewFilters(Rule{Mode: "copy", Filters: filters}, samples)
	if err != nil || got.Result != "allowed" {
		t.Fatalf("the album caption should match the whole group: %+v %v", got, err)
	}
	smart := Rule{Mode: "smart", Filters: filters}
	got, err = PreviewFilters(smart, samples)
	if err != nil || got.Result != "awaiting_output" {
		t.Fatalf("a future AI output must remain undecided: %+v %v", got, err)
	}
	samples[0].OutputText = &rewrite
	got, err = PreviewFilters(smart, samples)
	if err != nil || got.Reason != "filter_output" {
		t.Fatalf("the delivery filter missed the sample output: %+v %v", got, err)
	}
	samples[1].Size = 0
	got, err = PreviewFilters(smart, samples)
	if err != nil || got.Reason != "filter_media_size_unknown" {
		t.Fatalf("a size-constrained attachment needs known bytes: %+v %v", got, err)
	}
	samples[1].Forwarded = true
	got, err = PreviewFilters(smart, samples)
	if err != nil || got.Reason != "filter_forwarded" {
		t.Fatalf("a forwarded album part passed the original-only filter: %+v %v", got, err)
	}
}

func TestFilterHandlesOlderMappingsAndExemptsDeletion(t *testing.T) {
	b := Batch{Rule: Rule{Filters: &RuleFilters{OriginalOnly: true, OutputBlacklist: []string{"release"}}},
		Items: []Mapping{{Desired: Content{Kind: "text", Text: "Release"}}}}
	if result := b.FilterSource(); result.Code != "filter_origin_unknown" {
		t.Fatalf("an older snapshot was treated as a verified original: %+v", result)
	}
	b.Items[0].Desired.OriginKnown = true
	if result := b.FilterSource(); result.Status != "" {
		t.Fatalf("a verified original was blocked: %+v", result)
	}
	b.Items[0].Deleted = true
	if input, output := b.FilterSource(), b.FilterOutput(); input.Status != "" || output.Status != "" {
		t.Fatalf("content policy blocked an authorized deletion: %+v %+v", input, output)
	}
}

func TestUnsetAttachmentFiltersAllowAllTypesAndSizes(t *testing.T) {
	samples := []FilterSample{{Kind: "document", Size: 350 << 20}, {Kind: "photo", Size: 0}}
	for _, filters := range []*RuleFilters{nil, {}, {MediaKinds: []string{}, MaxMediaBytes: 0}} {
		rule := Rule{Mode: "copy", Filters: filters}
		preview, err := PreviewFilters(rule, samples)
		if err != nil || preview.Result != "allowed" {
			t.Fatalf("unset attachment filters blocked a sample: %+v %v", preview, err)
		}
		batch := Batch{Rule: rule, Items: []Mapping{
			{Desired: Content{Kind: "document", Media: Media{Size: samples[0].Size}}},
			{Desired: Content{Kind: "photo"}},
		}}
		if result := batch.FilterSource(); result.Status != "" {
			t.Fatalf("unset attachment filters blocked delivery: %+v", result)
		}
	}
}

func TestFooterTemplateVariablesRenderThroughPreview(t *testing.T) {
	rule := Rule{
		Mode: "copy", SourceChat: -1001234567890, SourceUsername: "source", SourceTitle: "Source *title*",
		TargetChat: -1009876543210, TargetUsername: "target", TargetTitle: "Target title", FooterBotUsername: "assistant_bot",
		Filters: &RuleFilters{Footer: "{source_title} | {target_title} | {source_channel} | {message_id} | [Source]({source_link}) {target_channel}\n🌸[助推](https://t.me/boost/{target_channel}) | {assistant_bot} | {submission}"},
	}
	result, err := PreviewFilters(rule, []FilterSample{{Text: "原帖", Kind: "text", MessageID: 15}})
	if err != nil || result.Result != "allowed" || result.Output[0] != "原帖\n\nSource *title* | Target title | -1001234567890 | 15 | Source target\n🌸助推 | 助手BOT | 投稿" {
		t.Fatalf("template variables did not render: %+v %v", result, err)
	}
	links := map[string]bool{}
	for _, entity := range result.OutputEntities[0] {
		if entity.Type == "text_link" {
			links[entity.URL] = true
		}
	}
	for _, link := range []string{"https://t.me/source/15", "https://t.me/boost/target", "https://t.me/assistant_bot", "https://t.me/assistant_bot?start=submit"} {
		if !links[link] {
			t.Fatalf("template link %s missing: %+v", link, result.OutputEntities[0])
		}
	}
}
