// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mtproto

import (
	"context"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestNativeRichMessagesKeepReplyButtonsAndStableID(t *testing.T) {
	symbol := 0
	var firstID int64
	invoker := mockInvokerFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		symbol++
		switch req := input.(type) {
		case *tg.MessagesSendMessageRequest:
			if req.Message != "" || len(req.Entities) != 0 || req.RichMessage == nil {
				t.Fatalf("expected native Rich Message, got %+v", req)
			}
			reply, ok := req.ReplyTo.(*tg.InputReplyToMessage)
			if !ok || reply.ReplyToMsgID != 55 || req.ReplyMarkup == nil || !req.Silent {
				t.Fatalf("missing reply or buttons: %+v", req)
			}
			if symbol == 1 {
				md, ok := req.RichMessage.(*tg.InputRichMessageMarkdown)
				if !ok || md.Markdown != "**正文**" {
					t.Fatalf("unexpected Markdown payload: %+v", req.RichMessage)
				}
				firstID = req.RandomID
				return tgerr.New(400, "RICH_MESSAGE_MARKDOWN_INVALID")
			}
			plain, ok := req.RichMessage.(*tg.InputRichMessage)
			if !ok || len(plain.Blocks) != 1 || req.RandomID != firstID {
				t.Fatalf("retry changed message kind or ID: %+v", req)
			}
			return encodeReply(output, &tg.UpdateShortSentMessage{ID: 22})
		case *tg.MessagesEditMessageRequest:
			if req.ID != 22 || (req.ReplyMarkup == nil) != (symbol == 5) {
				t.Fatalf("unexpected edit: %+v", req)
			}
			if symbol != 4 {
				if req.RichMessage == nil || len(req.Entities) != 0 || req.Message != "" {
					t.Fatalf("edit bypassed rich transport: %+v", req)
				}
			} else if _, hasText := req.GetMessage(); hasText || req.RichMessage != nil {
				t.Fatalf("markup-only edit sent new content: %+v", req)
			}
			return encodeReply(output, &tg.Updates{})
		default:
			t.Fatalf("unexpected RPC %T", input)
			return nil
		}
	})
	client := NewClientFromInvoker(invoker, WithRichMessages())
	if err := client.Peers().Put(CachedPeer{MarkedID: 321, RawID: 321, Kind: PeerKindUser, AccessHash: 123, HasAccessHash: true}); err != nil {
		t.Fatal(err)
	}
	buttons := [][]InlineButton{{{Text: "管理", Data: "test"}}}
	actions := NewGuardActions(client)
	id, err := actions.SendOnce(t.Context(), 321, "**正文**", SendOptions{
		ParseMode: "markdown", Buttons: buttons, ReplyToMsgID: 55, Silent: true,
	}, 77)
	if err != nil || id != 22 || firstID != 77 {
		t.Fatalf("unexpected send: id=%d err=%v randomID=%d", id, err, firstID)
	}
	if err := client.EditMessage(t.Context(), int64(321), id, "<b>更新</b>\n详情", SendOptions{ParseMode: "html", Buttons: buttons}); err != nil {
		t.Fatal(err)
	}
	if err := client.EditMessage(t.Context(), int64(321), id, "", SendOptions{Buttons: buttons}); err != nil {
		t.Fatal(err)
	}
	if err := client.EditMessage(t.Context(), int64(321), id, "已完成", SendOptions{Buttons: [][]InlineButton{}}); err != nil {
		t.Fatal(err)
	}
	if symbol != 5 {
		t.Fatalf("expected five native RPC calls, got %d", symbol)
	}
}

func TestNativeRichChannelSnapshotCompletesPartialDocument(t *testing.T) {
	channel := &tg.InputChannel{ChannelID: 2039687763, AccessHash: 31}
	chat := &tg.PeerChannel{ChannelID: channel.ChannelID}
	partial := &tg.Message{ID: 10301, PeerID: chat}
	partial.SetRichMessage(tg.RichMessage{Part: true, Blocks: []tg.PageBlockClass{
		&tg.PageBlockHeading1{Text: &tg.TextPlain{Text: "Partial"}},
	}})
	full := &tg.Message{ID: partial.ID, PeerID: chat}
	full.SetRichMessage(tg.RichMessage{Blocks: []tg.PageBlockClass{
		&tg.PageBlockHeading1{Text: &tg.TextPlain{Text: "Complete body"}},
	}})
	calls := 0
	api := tg.NewClient(mockInvokerFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		calls++
		req, ok := input.(*tg.MessagesGetRichMessageRequest)
		if !ok || req.ID != partial.ID || req.Peer.(*tg.InputPeerChannel).AccessHash != channel.AccessHash {
			t.Fatalf("unexpected Rich request: %T", input)
		}
		return encodeReply(output, &tg.MessagesMessages{Messages: []tg.MessageClass{full}})
	}))
	got, err := completeChannelRichMessage(t.Context(), api, channel, PeerMarkedID(chat), partial)
	if err != nil || got == nil || calls != 1 {
		t.Fatalf("could not read the complete Rich message: %v", err)
	}
	doc, _ := got.GetRichMessage()
	if doc.Part || doc.Blocks[0].(*tg.PageBlockHeading1).Text.(*tg.TextPlain).Text != "Complete body" {
		t.Fatal("full Rich message was not used")
	}
	partial.Noforwards = true
	got, err = completeChannelRichMessage(t.Context(), api, channel, PeerMarkedID(chat), partial)
	if err != nil || got != partial || calls != 1 {
		t.Fatal("protected content triggered an additional fetch")
	}
}

func TestExplicitRichDocumentEdit(t *testing.T) {
	doc := &tg.RichMessage{Blocks: []tg.PageBlockClass{
		&tg.PageBlockHeading1{Text: &tg.TextPlain{Text: "Updated source"}},
	}}
	client := NewClientFromInvoker(mockInvokerFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesEditMessageRequest)
		if !ok || req.ID != 44 || req.Message != "" {
			t.Fatalf("unexpected edit request: %T", input)
		}
		native, ok := req.RichMessage.(*tg.InputRichMessage)
		if !ok || len(native.Blocks) != 1 {
			t.Fatal("did not send native Rich content")
		}
		if _, ok := native.Blocks[0].(*tg.PageBlockHeading1); !ok {
			t.Fatal("Rich edit lost the original heading")
		}
		return encodeReply(output, &tg.Updates{})
	}))
	if err := client.Peers().Put(CachedPeer{MarkedID: 321, RawID: 321, Kind: PeerKindUser, AccessHash: 123, HasAccessHash: true}); err != nil {
		t.Fatal(err)
	}
	if err := client.EditMessage(t.Context(), int64(321), 44, "", SendOptions{SourceRich: doc}); err != nil {
		t.Fatal(err)
	}
}

func TestRichTextPreservesClassicHTMLLineBreaks(t *testing.T) {
	client := NewClient()
	rich := client.inputRichMessage(t.Context(), "<b>通知</b>\n详情", SendOptions{ParseMode: "html"}).(*tg.InputRichMessage)
	block := rich.Blocks[0].(*tg.PageBlockParagraph)
	parts := block.Text.(*tg.TextConcat).Texts
	if len(parts) != 2 || parts[0].(*tg.TextBold).Text.(*tg.TextPlain).Text != "通知" ||
		parts[1].(*tg.TextPlain).Text != "\n详情" {
		t.Fatalf("unexpected rich text layout: %+v", parts)
	}
}

func TestRichHTMLUserLinkBecomesNativeProfileMention(t *testing.T) {
	client := NewClient()
	if err := client.Peers().Put(CachedPeer{MarkedID: 12345, RawID: 12345, Kind: PeerKindUser, AccessHash: 456, HasAccessHash: true}); err != nil {
		t.Fatal(err)
	}
	message := client.inputRichMessage(t.Context(), `用户：<a href="tg://user?id=12345">示例 &amp; 成员</a>`, SendOptions{ParseMode: "html"}).(*tg.InputRichMessage)
	if len(message.Users) != 1 || message.Users[0].(*tg.InputUser).AccessHash != 456 {
		t.Fatalf("missing profile reference: %+v", message.Users)
	}
	parts := message.Blocks[0].(*tg.PageBlockParagraph).Text.(*tg.TextConcat).Texts
	name, ok := parts[1].(*tg.TextMentionName)
	if !ok || name.UserID != 12345 || name.Text.(*tg.TextPlain).Text != "示例 & 成员" {
		t.Fatalf("missing profile mention: %+v", parts)
	}
}

func TestStripEmojiPreservesLinksAndPlainDigits(t *testing.T) {
	text := "👩🏽‍💻链接𠀀1️⃣ 🇨🇳 #1*️"
	spans := []EntitySpan{{Offset: 7, Length: 4, Kind: "text_url", URL: "https://example.test"}}
	cleaned, got := stripEmojiSpans(text, spans)
	if cleaned != "链接𠀀  #1*" || len(got) != 1 || got[0].Offset != 0 || got[0].Length != 4 || got[0].URL != spans[0].URL {
		t.Fatalf("unexpected sanitized text: %q %+v", cleaned, got)
	}
}

func TestRichForwardSanitizesServerEntitiesAndListItems(t *testing.T) {
	source := &tg.RichMessage{
		Blocks: []tg.PageBlockClass{
			&tg.PageBlockHeading1{Text: &tg.TextConcat{Texts: []tg.RichTextClass{
				&tg.TextURL{Text: &tg.TextPlain{Text: "source"}, URL: "https://t.me/demo/1", WebpageID: 999},
				&tg.TextPlain{Text: " "},
				&tg.TextBold{Text: &tg.TextHashtag{Text: &tg.TextPlain{Text: "#Sakiko_Leaks"}}},
			}}},
			&tg.PageBlockList{Items: []tg.PageListItemClass{
				&tg.PageListItemText{Text: &tg.TextConcat{Texts: []tg.RichTextClass{
					&tg.TextPlain{Text: "item "},
					&tg.TextMention{Text: &tg.TextPlain{Text: "@nahida_leak"}},
				}}},
			}},
			&tg.PageBlockBlockquote{
				Text:    &tg.TextAutoURL{Text: &tg.TextPlain{Text: "https://example.test"}},
				Caption: &tg.TextEmpty{},
			},
			&tg.PageBlockParagraph{Text: &tg.TextHashtag{Text: &tg.TextPlain{Text: "#安娜丝塔夏"}}},
		},
	}
	client := NewClient()
	payload := client.inputRichMessage(t.Context(), "", SendOptions{SourceRich: source}).(*tg.InputRichMessage)
	if payload.Noautolink {
		t.Fatal("expected Noautolink=false when server-detected entities were unwrapped")
	}
	h1 := payload.Blocks[0].(*tg.PageBlockHeading1).Text.(*tg.TextConcat).Texts
	if u := h1[0].(*tg.TextURL); u.WebpageID != 0 {
		t.Fatalf("expected WebpageID=0, got %d", u.WebpageID)
	}
	if bold, ok := h1[2].(*tg.TextBold); !ok || bold.Text.(*tg.TextPlain).Text != "#Sakiko_Leaks" {
		t.Fatalf("expected unwrapped hashtag in bold heading, got %#v", h1[2])
	}
	listItems := payload.Blocks[1].(*tg.PageBlockList).Items
	itemBlocks, ok := listItems[0].(*tg.PageListItemBlocks)
	if !ok || len(itemBlocks.Blocks) != 1 {
		t.Fatalf("expected PageListItemBlocks, got %#v", listItems[0])
	}
	itemParts := itemBlocks.Blocks[0].(*tg.PageBlockParagraph).Text.(*tg.TextConcat).Texts
	if p, ok := itemParts[1].(*tg.TextPlain); !ok || p.Text != "@nahida_leak" {
		t.Fatalf("expected unwrapped mention in list item, got %#v", itemParts[1])
	}
	if bq := payload.Blocks[2].(*tg.PageBlockBlockquote); bq.Text.(*tg.TextPlain).Text != "https://example.test" {
		t.Fatalf("expected unwrapped auto URL in blockquote, got %#v", bq.Text)
	}
	if p := payload.Blocks[3].(*tg.PageBlockParagraph); p.Text.(*tg.TextPlain).Text != "#安娜丝塔夏" {
		t.Fatalf("expected unwrapped hashtag paragraph, got %#v", p.Text)
	}

	rawA, err := EncodeRichDocument(source)
	if err != nil {
		t.Fatal(err)
	}
	rawB, err := EncodeRichDocument(&tg.RichMessage{Blocks: payload.Blocks})
	if err != nil {
		t.Fatal(err)
	}
	if !EqualRichDocuments(rawA, rawB) {
		t.Fatal("expected raw Telegram rich message and sanitized copy to be structurally equal")
	}
}
