// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package distribution

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

func TestRewriteTextKeepsTelegramEntities(t *testing.T) {
	original, spans := mtproto.ParseHTMLSpans(`<b>🚀 Headline</b>
<a href="https://example.test/article">Original source</a>
<tg-spoiler><i>Hidden story</i></tg-spoiler>`)
	source := Content{Kind: "text", Text: original, Entities: BotAPIEntities(spans)}
	input, ok := RewriteInput(source)
	if !ok || !strings.Contains(string(input), `"type":"text_link","url":"https://example.test/article"`) ||
		!strings.Contains(string(input), `"type":"spoiler","fixed":true`) || strings.Contains(string(input), "Hidden story") {
		t.Fatalf("unexpected model input: %s", input)
	}
	output := "🚀 " + strings.ReplaceAll(markRewriteText(source).Source, "🚀 Headline", "New headline")
	rewritten := formatRewrite(source, output)
	if rewritten.Text != "🚀 New headline\nOriginal source\nHidden story" || !ValidTextEntities(rewritten.Text, rewritten.Entities) {
		t.Fatalf("invalid rewritten content: %+v", rewritten)
	}
	got := make(map[models.MessageEntityType]string)
	encoded := utf16.Encode([]rune(rewritten.Text))
	for _, entity := range rewritten.Entities {
		got[entity.Type] = string(utf16.Decode(encoded[entity.Offset : entity.Offset+entity.Length]))
		if entity.Type == "text_link" && entity.URL != "https://example.test/article" {
			t.Fatalf("lost hyperlink destination: %+v", entity)
		}
	}
	want := map[models.MessageEntityType]string{"bold": "New headline", "text_link": "Original source", "spoiler": "Hidden story", "italic": "Hidden story"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("wrong entities after edit: %#v", got)
	}
	state, saved := saveRewriteText(rewritten)
	retry, ok := readRewriteText(source, state, saved)
	if !ok || !reflect.DeepEqual(retry, rewritten) {
		t.Fatal("cached output changed before retry")
	}
	for _, unmarked := range []string{"Model dropped every marker", strings.Replace(output, "⟦3⟧", "", 1), output + "⟦3⟧"} {
		if got := formatRewrite(source, unmarked); !reflect.DeepEqual(got, source) {
			t.Fatalf("invalid markers lost source formatting: %q", unmarked)
		}
	}
	if legacy, ok := readRewriteText(source, "ready", "Previously stored plain rewrite"); !ok || !reflect.DeepEqual(legacy, source) {
		t.Fatal("legacy queued output dropped source formatting")
	}
}

func TestRewriteTextParsesMarkdownFromPlainSource(t *testing.T) {
	source := Content{Kind: "photo", Text: "Plain caption", Media: Media{File: "unchanged"}}
	rewrite := formatRewrite(source, "**Caption** [Reference](https://example.test) ||preview||")
	if rewrite.Text != "Caption Reference preview" || rewrite.Media != source.Media || len(rewrite.Entities) != 3 ||
		rewrite.Entities[0].Type != "bold" || rewrite.Entities[1].URL != "https://example.test" ||
		rewrite.Entities[2].Type != "spoiler" || !ValidTextEntities(rewrite.Text, rewrite.Entities) {
		t.Fatalf("unexpected formatted caption: %+v", rewrite)
	}
}
