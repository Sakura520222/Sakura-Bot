// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

const sourceLinkVariable = "{source_link}"
const targetChannelVariable = "{target_channel}"

var footerVariablePattern = regexp.MustCompile(regexp.QuoteMeta(sourceLinkVariable) + "|@?" + regexp.QuoteMeta(targetChannelVariable))

func (f *RuleFilters) NeedsSourceLink() bool {
	return f != nil && (f.SourceLink || strings.Contains(f.Footer, sourceLinkVariable))
}

func (f *RuleFilters) NeedsTargetChannel() bool {
	return f != nil && strings.Contains(f.Footer, targetChannelVariable)
}

func compileFooter(template string) (Content, error) {
	text, spans := mtproto.ParseMarkdownSpans(strings.TrimSpace(template))
	footer := Content{Text: text, Entities: BotAPIEntities(spans)}
	preview := strings.NewReplacer(sourceLinkVariable, "https://t.me/preview/1", targetChannelVariable, "preview")
	for _, entity := range footer.Entities {
		if entity.Type == "text_link" && !validFooterURL(preview.Replace(entity.URL)) {
			return Content{}, ErrRuleFilters
		}
	}
	return footer, nil
}

func validFooterURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && (u.Scheme == "https" || u.Scheme == "http")
}

func renderFooter(footer Content, rule Rule, messageID int64) (Content, string) {
	f := rule.Filters
	var source, username, name, mention string
	if f.NeedsSourceLink() {
		source = sourcePostLink(rule, messageID)
		if source == "" {
			return Content{}, "transform_source_missing"
		}
	}
	if f.NeedsTargetChannel() {
		if handle := externalHandle.FindStringSubmatch(strings.TrimSpace(rule.TargetUsername)); handle != nil {
			username = handle[1]
		}
		name, mention = username, "@"+username
		if username == "" {
			name = strings.TrimSpace(rule.TargetTitle)
			if name == "" && rule.TargetChat != 0 {
				name = strconv.FormatInt(rule.TargetChat, 10)
			}
			if name == "" {
				return Content{}, "transform_target_missing"
			}
			mention = name
		}
	}
	// Substitute into the rendered text so metadata cannot introduce Markdown.
	labels := strings.NewReplacer(sourceLinkVariable, source, "@"+targetChannelVariable, mention, targetChannelVariable, name)
	footer, fits := replaceStyledText(footer, footerVariablePattern, func(dst []byte, src string, match []int) []byte {
		return append(dst, labels.Replace(src[match[0]:match[1]])...)
	}, true)
	if !fits {
		return Content{}, "transform_too_long"
	}
	footer.Entities = slices.Clone(footer.Entities)
	variables := strings.NewReplacer(sourceLinkVariable, source, targetChannelVariable, username)
	for i, entity := range footer.Entities {
		if entity.Type != "text_link" {
			continue
		}
		if username == "" && strings.Contains(entity.URL, targetChannelVariable) {
			return Content{}, "transform_target_missing"
		}
		entity.URL = variables.Replace(entity.URL)
		if !validFooterURL(entity.URL) {
			return Content{}, "filter_invalid"
		}
		footer.Entities[i] = entity
	}
	if f.SourceLink && !strings.Contains(f.Footer, sourceLinkVariable) {
		if footer.Text != "" {
			footer.Text += "\n"
		}
		footer.Entities = append(footer.Entities, models.MessageEntity{
			Type: "url", Offset: utf16Length(footer.Text), Length: len(source),
		})
		footer.Text += source
	}
	return footer, ""
}
