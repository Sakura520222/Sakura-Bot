// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestExtendedUsageUnmarshalProviders(t *testing.T) {
	// 1. OpenAI 标准扩展格式（cached_tokens + reasoning_tokens + audio_tokens）。
	openaiJSON := `{
		"prompt_tokens": 1200,
		"completion_tokens": 450,
		"total_tokens": 1650,
		"prompt_tokens_details": {"cached_tokens": 800, "audio_tokens": 30},
		"completion_tokens_details": {"reasoning_tokens": 200, "audio_tokens": 20}
	}`
	var u1 Usage
	if err := json.Unmarshal([]byte(openaiJSON), &u1); err != nil {
		t.Fatalf("解析 OpenAI Usage 失败: %v", err)
	}
	if u1.PromptTokens != 1200 || u1.CompletionTokens != 450 || u1.CacheReadTokens != 800 || u1.ReasoningTokens != 200 || u1.AudioTokens != 50 || u1.Source != UsageSourceProvider {
		t.Fatalf("OpenAI Usage 归一化不符: %+v", u1)
	}

	// 2. DeepSeek / Anthropic 兼容字段。
	anthropicJSON := `{
		"input_tokens": 900,
		"output_tokens": 300,
		"cache_read_input_tokens": 500,
		"cache_creation_input_tokens": 120,
		"image_tokens": 85
	}`
	var u2 Usage
	if err := json.Unmarshal([]byte(anthropicJSON), &u2); err != nil {
		t.Fatalf("解析 Anthropic Usage 失败: %v", err)
	}
	if u2.PromptTokens != 900 || u2.CompletionTokens != 300 || u2.TotalTokens != 1200 ||
		u2.CacheReadTokens != 500 || u2.CacheWriteTokens != 120 || u2.ImageTokens != 85 || u2.Source != UsageSourceProvider {
		t.Fatalf("Anthropic Usage 归一化不符: %+v", u2)
	}
}

func TestStreamDisconnectAndMissingUsageFallbackEstimation(t *testing.T) {
	// 模拟 SSE 收到部分 content 与 reasoning_content 后未发 [DONE] 即断流且无 usage 分片。
	sse := strings.Join([]string{
		`data: {"id":"cmpl-1","model":"deepseek-r1","choices":[{"index":0,"delta":{"reasoning_content":"先分析问题背景与约束条件"}}]}`,
		``,
		`data: {"id":"cmpl-1","model":"deepseek-r1","choices":[{"index":0,"delta":{"content":"这是已输出给用户的部分结论文本"}}]}`,
		``,
	}, "\n")
	st := &Stream{
		ctx:         context.Background(),
		scanner:     bufio.NewScanner(strings.NewReader(sse)),
		promptBytes: 600,
	}
	for {
		_, err := st.Next()
		if err != nil {
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("断流应返回 ErrUnexpectedEOF，got=%v", err)
			}
			break
		}
	}
	u := st.EffectiveUsage()
	if u.Source != UsageSourceEstimated {
		t.Fatalf("断流兜底应标记 estimated_fallback，got=%q", u.Source)
	}
	if u.PromptTokens < 200 || u.CompletionTokens <= 0 || u.ReasoningTokens <= 0 || u.TotalTokens != u.PromptTokens+u.CompletionTokens {
		t.Fatalf("断流估算结果不合理: %+v", u)
	}
}

// TestPromptEstimateExcludesInlineImagePayload 确认兜底估算不会把内联 base64 图片的编码串当成文本 token：
// 图片识别与 Guard 视觉都会把图片以 data: URL 内联进请求体，按原始字节数估算会让一张几百 KB 的图片
// 被算成十几万 token，进而在供应商未回报 usage 时被严重高估计费。
func TestPromptEstimateExcludesInlineImagePayload(t *testing.T) {
	text := "请识别这张图片中的文字"
	inline := "data:image/png;base64," + strings.Repeat("A", 500_000)
	remote := "https://cdn.example.com/photos/12345.png"
	messages := []Message{
		{Role: "system", Content: &text},
		{Role: "user", Parts: []ContentPart{
			{Type: "text", Text: text},
			{Type: "image_url", ImageURL: &ImageURL{URL: inline}},
		}},
		{Role: "user", Parts: []ContentPart{{Type: "image_url", ImageURL: &ImageURL{URL: remote}}}},
	}

	// 纯文本请求：字节数原样计入。
	if got := promptEstimateBytes(600, []Message{{Role: "user", Content: &text}}); got != 600 {
		t.Fatalf("无内联图片时不应改写字节数，got=%d", got)
	}

	// 含内联图片：请求体约 50 万字节，但估算只应比纯文本部分多出每张图片的固定额度。
	bodyBytes := 40 + 3*len(text) + len(inline) + len(remote)
	got := promptEstimateBytes(bodyBytes, messages)
	want := bodyBytes - len(inline) + inlineImageEstimateBytes
	if got != want {
		t.Fatalf("内联图片应折算为固定额度: got=%d want=%d", got, want)
	}
	if usage := EstimateUsageFromCounts(got, 0, 0); usage.PromptTokens > 2*inlineImageEstimateBytes/3 {
		t.Fatalf("含一张内联图片的短提示不应被估成大量 token: %+v", usage)
	}

	// 远程 URL 图片在请求体中本来就只有短短一段地址，保持原样计入，不重复折算。
	withRemoteOnly := []Message{{Role: "user", Parts: []ContentPart{{Type: "image_url", ImageURL: &ImageURL{URL: remote}}}}}
	if got := promptEstimateBytes(300, withRemoteOnly); got != 300 {
		t.Fatalf("仅含远程 URL 图片时不应改写字节数，got=%d", got)
	}
}

func TestSplitMessagesForContextWindow(t *testing.T) {
	sys := Message{Role: "system", Content: Str("系统指令")}
	m1 := Message{Role: "user", Content: Str(strings.Repeat("甲", 300))}
	m2 := Message{Role: "user", Content: Str(strings.Repeat("乙", 300))}
	m3 := Message{Role: "user", Content: Str(strings.Repeat("丙", 300))}
	all := []Message{sys, m1, m2, m3}

	// 大窗口绝不无谓分块。
	single := SplitMessagesForContextWindow(all, 128000, 4096)
	if len(single) != 1 || len(single[0]) != 4 {
		t.Fatalf("未超窗口不应切分: got %d batches", len(single))
	}

	// 超出模型物理 context_window 时自动保留 system 前缀安全分块。
	chunked := SplitMessagesForContextWindow(all, 500, 100)
	if len(chunked) < 2 {
		t.Fatalf("超物理窗口应拆分为多批，got=%d", len(chunked))
	}
	for i, batch := range chunked {
		if len(batch) < 2 || batch[0].Role != "system" {
			t.Fatalf("第 %d 批应保留 system prompt 与业务消息: %+v", i, batch)
		}
	}
}
