// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	tl "github.com/gotd/td/tg"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
)

type richPublisherFixture struct {
	t         *testing.T
	connected bool
	sent      *tl.RichMessage
	edited    *tl.RichMessage
}

func (p *richPublisherFixture) IsConnected() bool { return p.connected }

func (p *richPublisherFixture) SendMessage(_ context.Context, target any, text string, o mtproto.SendOptions) (int, error) {
	if target != int64(-1002345761655) || text != "" || o.SourceRich == nil || o.ReplyToMsgID != 15 {
		p.t.Fatal("Rich copy did not use the native document and preserve the reply")
	}
	p.sent = o.SourceRich
	return 44, nil
}

func (p *richPublisherFixture) EditMessage(_ context.Context, target any, id int, text string, o mtproto.SendOptions) error {
	if target != int64(-1002345761655) || id != 44 || text != "" || o.SourceRich == nil {
		p.t.Fatal("Rich copy edit did not use the original receipt and native document")
	}
	p.edited = o.SourceRich
	return nil
}

func TestNativeRichDistributionPreservesBlocks(t *testing.T) {
	source := &tl.RichMessage{Blocks: []tl.PageBlockClass{
		&tl.PageBlockHeading1{Text: &tl.TextPlain{Text: "🚀 Rich headline"}},
		&tl.PageBlockParagraph{Text: &tl.TextConcat{Texts: []tl.RichTextClass{
			&tl.TextURL{Text: &tl.TextPlain{Text: "Source article"}, URL: "https://example.test/article"},
			&tl.TextPlain{Text: " "},
			&tl.TextSpoiler{Text: &tl.TextPlain{Text: "Hidden notes"}},
			&tl.TextCustomEmoji{DocumentID: 77, Alt: "💠"},
		}}},
	}}
	raw := &tl.Message{}
	raw.SetRichMessage(*source)
	message := &mtproto.IncomingMessage{ID: 10301, Date: time.Unix(1795958258, 0), IsBroadcast: true, Raw: raw}
	content, ok := distribution.FromMTProto(message, false)
	if !ok || len(content.Rich) == 0 || !strings.Contains(content.Text, "🚀 Rich headline") || !strings.Contains(content.Text, "Hidden notes💠") || len(content.Entities) != 1 ||
		content.Entities[0].Type != "spoiler" || !distribution.ValidTextEntities(content.Text, content.Entities) {
		t.Fatalf("Rich-only source was not captured: %+v", content)
	}
	wire, err := json.Marshal(content)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(wire, &content); err != nil {
		t.Fatal(err)
	}
	b := distribution.Batch{Publish: true, ReplyTarget: 15, Rule: distribution.Rule{
		Mode: "copy", TargetChat: -1002345761655, TargetUsername: "fireflymc",
		External: &distribution.ExternalSource{Username: "fireflyleak"},
		Filters:  &distribution.RuleFilters{Keywords: []string{"💠"}, Footer: "[原帖]({source_link}) @{target_channel}"},
	}, Items: []distribution.Mapping{{SourceID: 10301, Desired: content}}}
	if x := b.FilterSource(); x.Status != "" {
		t.Fatalf("Rich source text did not reach the filters: %+v", x)
	}
	if x := b.PrepareOutput(); x.Status != "" || !b.OutputTransformed {
		t.Fatalf("Rich footer was not appended: %+v", x)
	}
	pub := &richPublisherFixture{t: t}
	r := &Runtime{richPublisher: pub}
	if x := r.deliver(t.Context(), b); x.Status != "pending" {
		t.Fatalf("offline native sender was not retriable: %+v", x)
	}
	pub.connected = true
	out := r.deliver(t.Context(), b)
	if out.Status != "sent" || len(out.IDs) != 1 || out.IDs[0] != 44 || len(out.Applied) != 1 ||
		pub.sent == nil || len(pub.sent.Blocks) != 3 {
		t.Fatalf("Rich publication failed: %+v", out)
	}
	if _, ok := pub.sent.Blocks[0].(*tl.PageBlockHeading1); !ok {
		t.Fatal("original heading was flattened")
	}
	nodes := pub.sent.Blocks[1].(*tl.PageBlockParagraph).Text.(*tl.TextConcat).Texts
	if nodes[0].(*tl.TextURL).URL != "https://example.test/article" || nodes[2].(*tl.TextSpoiler).Text.(*tl.TextPlain).Text != "Hidden notes" {
		t.Fatal("original link or spoiler was lost")
	}
	if emoji, ok := nodes[3].(*tl.TextCustomEmoji); !ok || emoji.DocumentID != 77 || emoji.Alt != "💠" {
		t.Fatal("native custom emoji was lost")
	}
	footer := pub.sent.Blocks[2].(*tl.PageBlockParagraph).Text.(*tl.TextConcat).Texts
	mention, ok := footer[len(footer)-1].(*tl.TextURL)
	if footer[0].(*tl.TextURL).URL != "https://t.me/fireflyleak/10301" ||
		!strings.Contains(out.Applied[0].Text, "@fireflymc") || !ok || mention.URL != "https://t.me/fireflymc" {
		t.Fatal("footer source link or target did not render")
	}
	raw.SetRichMessage(*pub.sent)
	observed, _ := distribution.FromMTProto(message, false)
	if conflict := distribution.TargetContentConflict(out.Applied[0], observed); conflict != "" {
		t.Fatalf("receipt disagreed with the real rich block shape: %s", conflict)
	}
	legacy := out.Applied[0]
	legacy.Text = strings.ReplaceAll(legacy.Text, "💠", "")
	if conflict := distribution.TargetContentConflict(legacy, observed); conflict != "" {
		t.Fatalf("an older stored Rich projection was mistaken for a manual edit: %s", conflict)
	}
	// Changing only the heading level on Telegram must be detected as an edit.
	pub.sent.Blocks[0] = &tl.PageBlockHeading2{Text: &tl.TextPlain{Text: "🚀 Rich headline"}}
	raw.SetRichMessage(*pub.sent)
	observed, _ = distribution.FromMTProto(message, false)
	if conflict := distribution.TargetContentConflict(out.Applied[0], observed); conflict != distribution.TargetChanged {
		t.Fatalf("manual formatting edit was missed: %s", conflict)
	}

	b.Publish = false
	b.Rule.Delete = "mark"
	b.Rule.Locale = "en-US"
	b.Items[0].TargetID, b.Items[0].Applied, b.Items[0].Deleted = 44, out.Applied[0], true
	out = r.deliver(t.Context(), b)
	if out.Status != "marked" || pub.edited == nil || len(pub.edited.Blocks) != 4 {
		t.Fatalf("marking a deleted source removed the native Rich document: %+v", out)
	}
	message.ProtectedContent = true
	protected, valid := distribution.FromMTProto(message, false)
	if !valid || !protected.Protected || len(protected.Rich) != 0 || protected.Text != "" {
		t.Fatal("protected Rich content entered the copy queue")
	}
}
