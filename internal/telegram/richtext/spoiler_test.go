package richtext

import "testing"

func TestNativeMarkdownSpoilerKeepsMarkupAndLiteralCode(t *testing.T) {
	input := "## 标题\n- **[链接](https://t.me/demo/1)**：||**剧情🌸**||\n" +
		"\n行内代码 `||literal||`\n\n" +
		"```txt\n||fenced||\n```\n" +
		"转义 \\|\\|字面\\|\\|\n|a||b|\n<code>||html||</code>\n没有闭合 ||"
	want := "## 标题\n- **[链接](https://t.me/demo/1)**：<tg-spoiler>**剧情🌸**</tg-spoiler>\n" +
		"\n行内代码 `||literal||`\n\n" +
		"```txt\n||fenced||\n```\n" +
		"转义 \\|\\|字面\\|\\|\n|a||b|\n<code>||html||</code>\n没有闭合 ||"
	if got := Markdown(input); got != want {
		t.Fatalf("unexpected Rich Markdown: %q", got)
	}
}

func TestSpoilerDraftAndEscapedPreview(t *testing.T) {
	if got := DraftMarkdown("公开。||隐私\n仍在生成"); got != "公开。" {
		t.Fatalf("unfinished spoiler became visible: %q", got)
	}
	if got := HTMLPreview("||<i>内容</i>||\n前缀 ||未闭合"); got != "<tg-spoiler>&lt;i&gt;内容&lt;/i&gt;</tg-spoiler><br>前缀 " {
		t.Fatalf("unexpected HTML preview: %q", got)
	}
}
