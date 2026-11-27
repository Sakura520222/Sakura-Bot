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
