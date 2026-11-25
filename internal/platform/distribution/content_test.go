// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCanonicalEntitiesAndProtectedPosts(t *testing.T) {
	raw := `{"edited_channel_post":{"message_id":8,"date":10,"edit_date":12,"text":"😀link","reply_to_message":{"message_id":5},"entities":[{"type":"custom_emoji","offset":0,"length":2,"custom_emoji_id":"123"},{"type":"text_link","offset":2,"length":4,"url":"https://example.org"}]}}`
	c, ok := DecodeUpdate(json.RawMessage(raw))
	if !ok || c.Changed != 12 || c.ReplyTo != 5 || len(c.Entities) != 2 || c.Entities[0].CustomEmojiID != "123" {
		t.Fatalf("canonical: %+v", c)
	}
	if _, ok = DecodeUpdate(json.RawMessage(strings.Replace(raw, `"length":2`, `"length":1`, 1))); ok {
		t.Fatal("split a surrogate pair")
	}
	flagged := strings.Replace(raw, `"text":"😀link"`, `"text":"😀link","has_protected_content":true`, 1)
	c, ok = DecodeUpdate(json.RawMessage(flagged))
	if !ok || !c.Protected || c.Text != "" || len(c.Entities) != 0 {
		t.Fatal("retained protected body")
	}
	c = Content{Kind: "text", Text: "hello"}
	en, _ := MarkDeleted(c, "en-US")
	zh, _ := MarkDeleted(c, "zh-CN")
	if !strings.Contains(en.Text, "Source deleted") || !strings.Contains(zh.Text, "已删除") {
		t.Fatalf("wrong marker: %s / %s", en.Text, zh.Text)
	}
}
