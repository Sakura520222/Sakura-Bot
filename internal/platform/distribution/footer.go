// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"fmt"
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

const oldDefaultFooter = "[Source]({source_link}) {target_channel}\n🌸[助推](https://t.me/boost/{target_channel}) | {assistant_bot} | {submission}"

func normalizeDefaultFooter(footer string) string {
	if footer == oldDefaultFooter {
		return strings.Replace(footer, targetChannelVariable, "@"+targetChannelVariable, 1)
	}
	return footer
}

var footerVariablePattern = regexp.MustCompile(`\{(?:source_link|source_title|source_channel|target_title|message_id)\}|@?\{target_channel\}`)

func (f *RuleFilters) NeedsSourceLink() bool {
	return f != nil && (f.SourceLink || strings.Contains(f.Footer, sourceLinkVariable))
}

func (f *RuleFilters) NeedsTargetChannel() bool {
	return f != nil && (strings.Contains(f.Footer, targetChannelVariable) || strings.Contains(f.Footer, "{target_title}"))
}

func (f *RuleFilters) NeedsSourceMetadata() bool {
	return f.NeedsSourceLink() || f != nil && (strings.Contains(f.Footer, "{source_title}") || strings.Contains(f.Footer, "{source_channel}"))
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
	if strings.Contains(f.Footer, "{assistant_bot}") || strings.Contains(f.Footer, "{submission}") {
		var assistant, submission string
		if user := PublicChannelUsername(rule.FooterBotUsername); user != "" {
			assistant = fmt.Sprintf("[助手BOT](https://t.me/%s)", user)
			submission = fmt.Sprintf("[投稿](https://t.me/%s?start=submit)", user)
		}
		expanded := strings.NewReplacer("{assistant_bot}", assistant, "{submission}", submission).Replace(normalizeDefaultFooter(f.Footer))
		var err error
		footer, err = compileFooter(expanded)
		if err != nil {
			return Content{}, "filter_invalid"
		}
	}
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
	sourceTitle, sourceUsername := rule.SourceTitle, rule.SourceUsername
	if rule.External != nil {
		sourceTitle, sourceUsername = rule.External.Title, rule.External.Username
	}
	sourceID := ""
	if rule.SourceChat != 0 {
		sourceID = strconv.FormatInt(rule.SourceChat, 10)
	}
	if sourceTitle == "" {
		sourceTitle = sourceUsername
		if sourceTitle == "" {
			sourceTitle = sourceID
		}
	}
	targetTitle := rule.TargetTitle
	if targetTitle == "" {
		targetTitle = name
	}
	if username != "" {
		footer = linkFooterTargetMentions(footer, username)
	}
	labels := strings.NewReplacer(sourceLinkVariable, source, "@"+targetChannelVariable, mention, targetChannelVariable, name,
		"{source_title}", sourceTitle, "{source_channel}", sourceID, "{target_title}", targetTitle,
		"{message_id}", strconv.FormatInt(messageID, 10))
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

// Add the link before substituting the label so the existing UTF-16 edit
// mapping also moves it past any preceding variables.
func linkFooterTargetMentions(footer Content, username string) Content {
	token := "@" + targetChannelVariable
	footer.Entities = slices.Clone(footer.Entities)
	for _, match := range footerVariablePattern.FindAllStringIndex(footer.Text, -1) {
		if footer.Text[match[0]:match[1]] != token {
			continue
		}
		start := utf16Length(footer.Text[:match[0]])
		length := utf16Length(token)
		if slices.ContainsFunc(footer.Entities, func(entity models.MessageEntity) bool {
			overlaps := entity.Offset < start+length && entity.Offset+entity.Length > start
			return overlaps && (!formattingEntity(entity.Type) || entity.Type == "code" || entity.Type == "pre")
		}) {
			continue
		}
		footer.Entities = append(footer.Entities, models.MessageEntity{
			Type: "text_link", Offset: start, Length: length, URL: "https://t.me/" + username,
		})
	}
	return footer
}
