package mtproto

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestRichMarkdownAndFallbackKeepNativeSpoiler(t *testing.T) {
	client := &Client{}
	const text = "## 主题\n- **剧情**：||被隐藏的身份🌸||"
	native, ok := client.inputRichMessage(t.Context(), text, SendOptions{ParseMode: "markdown"}).(*tg.InputRichMessageMarkdown)
	if !ok || native.Markdown != "## 主题\n- **剧情**：<tg-spoiler>被隐藏的身份🌸</tg-spoiler>" {
		t.Fatalf("invalid native payload: %+v", native)
	}
	word := client.richMarkupFallback(t.Context(), "||剧透🌸||", "markdown").Blocks[0].(*tg.PageBlockParagraph).Text
	spoiler, ok := word.(*tg.TextSpoiler)
	if !ok || spoiler.Text.(*tg.TextPlain).Text != "剧透🌸" {
		t.Fatalf("format fallback exposed the spoiler: %+v", word)
	}
}

func TestRichForwardReusesBlocksAndMediaReferences(t *testing.T) {
	native := &tg.TextSpoiler{Text: &tg.TextPlain{Text: "片段"}}
	block := &tg.PageBlockParagraph{Text: native}
	source := &tg.RichMessage{
		Rtl: true, Blocks: []tg.PageBlockClass{block},
		Photos: []tg.PhotoClass{&tg.Photo{ID: 18, AccessHash: 9, FileReference: []byte{7}}},
	}
	client := &Client{}
	payload := client.inputRichMessage(t.Context(), "[来源](https://t.me/demo/7)", SendOptions{SourceRich: source}).(*tg.InputRichMessage)
	if len(source.Blocks) != 1 || len(payload.Blocks) != 2 || payload.Blocks[0] != block ||
		!payload.Rtl || payload.Photos[0].(*tg.InputPhoto).ID != 18 {
		t.Fatalf("native source changed: %+v", payload)
	}
	footer := payload.Blocks[1].(*tg.PageBlockParagraph).Text
	if link, ok := footer.(*tg.TextURL); !ok || link.URL != "https://t.me/demo/7" {
		t.Fatalf("footer link was lost: %+v", footer)
	}
}
