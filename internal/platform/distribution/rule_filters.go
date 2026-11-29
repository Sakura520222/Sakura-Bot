// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/forwarding/rulefilter"
)

var ErrRuleFilters = errors.New("invalid distribution filters")

type RuleFilters struct {
	OriginalOnly      bool              `json:"forward_original_only,omitempty"`
	Keywords          []string          `json:"keywords,omitempty"`
	Blacklist         []string          `json:"blacklist,omitempty"`
	Patterns          []string          `json:"patterns,omitempty"`
	BlacklistPatterns []string          `json:"blacklist_patterns,omitempty"`
	OutputBlacklist   []string          `json:"output_blacklist_patterns,omitempty"`
	MediaKinds        []string          `json:"media_kinds,omitempty"`
	MaxMediaBytes     int64             `json:"max_media_bytes,omitempty"`
	Replacements      []TextReplacement `json:"replacements,omitempty"`
	Footer            string            `json:"footer,omitempty"`
	SourceLink        bool              `json:"source_link,omitempty"`
	RequireReview     bool              `json:"require_review,omitempty"`
}

const maxFilterEntries = 12
const maxFilterEntryBytes = 240

var filterMediaKinds = []string{"photo", "video", "document", "audio", "animation", "voice", "sticker", "video_note"}

type compiledFilters struct {
	input                    *RuleFilters
	include, exclude, output []*regexp.Regexp
}

func compileFilters(f *RuleFilters) (compiledFilters, error) {
	var out compiledFilters
	if f == nil {
		return out, nil
	}
	if f.MaxMediaBytes < 0 || len(f.MediaKinds) > len(filterMediaKinds) {
		return out, ErrRuleFilters
	}
	for _, kind := range f.MediaKinds {
		if !slices.Contains(filterMediaKinds, kind) {
			return out, ErrRuleFilters
		}
	}
	for _, terms := range [][]string{f.Keywords, f.Blacklist} {
		if !validFilterEntries(terms) {
			return out, ErrRuleFilters
		}
	}
	var err error
	out.input = f
	if out.include, err = compilePatterns(f.Patterns); err != nil {
		return compiledFilters{}, err
	}
	if out.exclude, err = compilePatterns(f.BlacklistPatterns); err != nil {
		return compiledFilters{}, err
	}
	if out.output, err = compilePatterns(f.OutputBlacklist); err != nil {
		return compiledFilters{}, err
	}
	return out, nil
}

func validFilterEntries(values []string) bool {
	if len(values) > maxFilterEntries {
		return false
	}
	for _, value := range values {
		if len(value) > maxFilterEntryBytes || strings.TrimSpace(value) == "" || !utf8.ValidString(value) {
			return false
		}
	}
	return true
}

func compilePatterns(patterns []string) ([]*regexp.Regexp, error) {
	if !validFilterEntries(patterns) {
		return nil, ErrRuleFilters
	}
	var result []*regexp.Regexp
	for _, pattern := range patterns {
		re, err := regexp.Compile("(?i)" + pattern)
		if err != nil {
			return nil, ErrRuleFilters
		}
		result = append(result, re)
	}
	return result, nil
}

func matchAny(text string, patterns []*regexp.Regexp) bool {
	for _, pattern := range patterns {
		if pattern.MatchString(text) {
			return true
		}
	}
	return false
}

func batchText(items []Mapping) string {
	var combined strings.Builder
	for _, item := range items {
		if item.Desired.Text == "" {
			continue
		}
		if combined.Len() > 0 {
			combined.WriteByte('\n')
		}
		combined.WriteString(item.Desired.Text)
	}
	return combined.String()
}

func (p compiledFilters) sourceReason(items []Mapping) string {
	if p.input == nil {
		return ""
	}
	f := p.input
	if f.OriginalOnly {
		for _, item := range items {
			content := item.Desired
			if content.Forwarded || content.Forward != nil {
				return "filter_forwarded"
			}
			if !content.OriginKnown {
				return "filter_origin_unknown"
			}
		}
	}
	text := batchText(items)
	if !rulefilter.Keywords(text, f.Keywords, f.Blacklist) {
		return "filter_keywords"
	}
	if matchAny(text, p.exclude) || (len(p.include) > 0 && (text == "" || !matchAny(text, p.include))) ||
		(text == "" && len(p.exclude) > 0) {
		return "filter_pattern"
	}
	for _, item := range items {
		c := item.Desired
		if c.Kind == "text" || c.Kind == "poll" {
			continue
		}
		if len(f.MediaKinds) > 0 && !slices.Contains(f.MediaKinds, c.Kind) {
			return "filter_media_kind"
		}
		if f.MaxMediaBytes > 0 {
			if c.Media.Size <= 0 {
				return "filter_media_size_unknown"
			}
			if c.Media.Size > f.MaxMediaBytes {
				return "filter_media_size"
			}
		}
	}
	return ""
}

func (r Rule) sameFilterMetadata(a, b Content) bool {
	f := r.Filters
	return f == nil || ((!f.OriginalOnly || a.OriginKnown == b.OriginKnown && a.Forwarded == b.Forwarded) &&
		(f.MaxMediaBytes == 0 || a.Media.Size == b.Media.Size))
}

func (p compiledFilters) outputReason(items []Mapping) string {
	if len(p.output) > 0 && matchAny(batchText(items), p.output) {
		return "filter_output"
	}
	return ""
}

// FilterSource runs before a smart rewrite or a Telegram send. Every part of
// an album shares one decision, while deletion sync follows its own rule.
func (b Batch) FilterSource() Outcome {
	if b.Rule.Filters == nil || len(b.Items) == 0 || b.Items[0].Deleted {
		return Outcome{}
	}
	filters, err := compileFilters(b.Rule.Filters)
	if err != nil {
		return Outcome{Status: "blocked", Code: "filter_invalid"}
	}
	if reason := filters.sourceReason(b.Items); reason != "" {
		return Outcome{Status: "blocked", Code: reason}
	}
	return Outcome{}
}

func (b Batch) FilterOutput() Outcome {
	if b.Rule.Filters == nil || len(b.Items) == 0 || b.Items[0].Deleted || len(b.Rule.Filters.OutputBlacklist) == 0 {
		return Outcome{}
	}
	patterns, err := compilePatterns(b.Rule.Filters.OutputBlacklist)
	if err != nil {
		return Outcome{Status: "blocked", Code: "filter_invalid"}
	}
	if reason := (compiledFilters{output: patterns}).outputReason(b.Items); reason != "" {
		return Outcome{Status: "blocked", Code: reason}
	}
	return Outcome{}
}

type FilterSample struct {
	Text       string  `json:"text"`
	Kind       string  `json:"kind"`
	Size       int64   `json:"size_bytes,omitempty"`
	Forwarded  bool    `json:"forwarded,omitempty"`
	MessageID  int64   `json:"message_id,omitempty"`
	OutputText *string `json:"output_text,omitempty"`
}

type FilterPreview struct {
	Result         string                   `json:"result"`
	Reason         string                   `json:"reason,omitempty"`
	Output         []string                 `json:"output,omitempty"`
	OutputEntities [][]models.MessageEntity `json:"output_entities,omitempty"`
	ReviewRequired bool                     `json:"review_required,omitempty"`
}

// PreviewFilters uses the production predicates with operator-supplied
// examples. A smart output remains undecided until an example is available.
func PreviewFilters(rule Rule, samples []FilterSample) (FilterPreview, error) {
	mode, f := rule.Mode, rule.Filters
	if (mode != "native" && mode != "copy" && mode != "smart") || len(samples) < 1 || len(samples) > 10 {
		return FilterPreview{}, ErrRuleFilters
	}
	filters, err := compileFilters(f)
	if err != nil {
		return FilterPreview{}, err
	}
	treatment, err := compileOutput(mode, f)
	if err != nil {
		return FilterPreview{}, err
	}
	items := make([]Mapping, 0, len(samples))
	for i, sample := range samples {
		if len(sample.Text) > 16<<10 || !utf8.ValidString(sample.Text) || sample.Size < 0 ||
			sample.MessageID < 0 || sample.MessageID > 2147483647 ||
			(sample.Kind == "text" && strings.TrimSpace(sample.Text) == "") ||
			sample.OutputText != nil && (mode != "smart" || len(*sample.OutputText) > 16<<10 || !utf8.ValidString(*sample.OutputText)) ||
			(sample.Kind != "text" && sample.Kind != "poll" && !slices.Contains(filterMediaKinds, sample.Kind)) {
			return FilterPreview{}, ErrRuleFilters
		}
		id := sample.MessageID
		if id == 0 {
			id = int64(i + 1)
		}
		items = append(items, Mapping{SourceID: id, Desired: Content{Text: sample.Text, Kind: sample.Kind,
			Media: Media{Size: sample.Size}, OriginKnown: true, Forwarded: sample.Forwarded}})
	}
	if reason := filters.sourceReason(items); reason != "" {
		return FilterPreview{Result: "blocked", Reason: reason}, nil
	}
	if mode == "smart" {
		for i, m := range items {
			if strings.TrimSpace(m.Desired.Text) != "" {
				if samples[i].OutputText == nil {
					return FilterPreview{Result: "awaiting_output"}, nil
				}
				output := strings.TrimSpace(*samples[i].OutputText)
				if output == "" || !m.Desired.fitsText(output) {
					return FilterPreview{Result: "blocked", Reason: "smart_output_invalid"}, nil
				}
				items[i].Desired.Text = output
			}
		}
	}
	batch := Batch{Rule: rule, Items: items, Publish: true}
	if f.changesOutput() {
		if reason := batch.transformOutput(treatment); reason != "" {
			return FilterPreview{Result: "blocked", Reason: reason}, nil
		}
	}
	output := make([]string, 0, len(batch.Items))
	entities := make([][]models.MessageEntity, 0, len(batch.Items))
	for _, item := range batch.Items {
		output = append(output, item.Desired.Text)
		entities = append(entities, item.Desired.Entities)
	}
	if reason := filters.outputReason(batch.Items); reason != "" {
		return FilterPreview{Result: "blocked", Reason: reason, Output: output, OutputEntities: entities}, nil
	}
	return FilterPreview{Result: "allowed", Output: output, OutputEntities: entities, ReviewRequired: rule.RequiresReview()}, nil
}
