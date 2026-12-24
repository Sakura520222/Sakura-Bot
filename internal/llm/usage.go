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
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"
)

// UsageSource 标识一次 AI 调用的用量来源（RFC §8.4）。
type UsageSource string

const (
	// UsageSourceProvider 表示由上游模型供应商直接回报的真实 Token 明细。
	UsageSourceProvider UsageSource = "provider_reported"
	// UsageSourceEstimated 表示流式断流、用户取消或兼容端点缺失 usage 时的本地保守估算兜底。
	UsageSourceEstimated UsageSource = "estimated_fallback"
)

// Usage 统计单次模型调用的完整多维 Token 用量（向后兼容旧版 PromptTokens/CompletionTokens/TotalTokens）。
type Usage struct {
	PromptTokens     int         `json:"prompt_tokens"`
	CompletionTokens int         `json:"completion_tokens"`
	TotalTokens      int         `json:"total_tokens"`
	CacheReadTokens  int         `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int         `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int         `json:"reasoning_tokens,omitempty"`
	ImageTokens      int         `json:"image_tokens,omitempty"`
	AudioTokens      int         `json:"audio_tokens,omitempty"`
	Source           UsageSource `json:"usage_source,omitempty"`
}

// HasReportedTokens 判断是否包含供应商回报的非零 Token 用量。
func (u Usage) HasReportedTokens() bool {
	return u.PromptTokens > 0 || u.CompletionTokens > 0 || u.TotalTokens > 0 ||
		u.CacheReadTokens > 0 || u.CacheWriteTokens > 0 || u.ReasoningTokens > 0 ||
		u.ImageTokens > 0 || u.AudioTokens > 0
}

// UnmarshalJSON 统一归一化 OpenAI / DeepSeek / Anthropic / OpenRouter 等不同兼容端点的 usage 字段格式。
func (u *Usage) UnmarshalJSON(data []byte) error {
	type promptDetails struct {
		CachedTokens int `json:"cached_tokens"`
		AudioTokens  int `json:"audio_tokens"`
		ImageTokens  int `json:"image_tokens"`
	}
	type completionDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
		AudioTokens     int `json:"audio_tokens"`
	}
	type wireUsage struct {
		PromptTokens             int                `json:"prompt_tokens"`
		InputTokens              int                `json:"input_tokens"`
		CompletionTokens         int                `json:"completion_tokens"`
		OutputTokens             int                `json:"output_tokens"`
		TotalTokens              int                `json:"total_tokens"`
		CacheReadTokens          int                `json:"cache_read_tokens"`
		CacheReadInputTokens     int                `json:"cache_read_input_tokens"`
		PromptCacheHitTokens     int                `json:"prompt_cache_hit_tokens"`
		CacheWriteTokens         int                `json:"cache_write_tokens"`
		CacheCreationInputTokens int                `json:"cache_creation_input_tokens"`
		PromptCacheMissTokens    int                `json:"prompt_cache_miss_tokens"`
		ReasoningTokens          int                `json:"reasoning_tokens"`
		ImageTokens              int                `json:"image_tokens"`
		AudioTokens              int                `json:"audio_tokens"`
		UsageSource              UsageSource        `json:"usage_source"`
		PromptTokensDetails      *promptDetails     `json:"prompt_tokens_details"`
		CompletionTokensDetails  *completionDetails `json:"completion_tokens_details"`
	}

	var w wireUsage
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}

	out := Usage{
		PromptTokens:     firstPositive(w.PromptTokens, w.InputTokens),
		CompletionTokens: firstPositive(w.CompletionTokens, w.OutputTokens),
		TotalTokens:      w.TotalTokens,
		CacheReadTokens:  firstPositive(w.CacheReadTokens, w.CacheReadInputTokens, w.PromptCacheHitTokens),
		CacheWriteTokens: firstPositive(w.CacheWriteTokens, w.CacheCreationInputTokens),
		ReasoningTokens:  w.ReasoningTokens,
		ImageTokens:      w.ImageTokens,
		AudioTokens:      w.AudioTokens,
		Source:           w.UsageSource,
	}
	if w.PromptTokensDetails != nil {
		if out.CacheReadTokens == 0 && w.PromptTokensDetails.CachedTokens > 0 {
			out.CacheReadTokens = w.PromptTokensDetails.CachedTokens
		}
		if out.ImageTokens == 0 && w.PromptTokensDetails.ImageTokens > 0 {
			out.ImageTokens = w.PromptTokensDetails.ImageTokens
		}
		if w.PromptTokensDetails.AudioTokens > 0 {
			out.AudioTokens += w.PromptTokensDetails.AudioTokens
		}
	}
	if w.CompletionTokensDetails != nil {
		if out.ReasoningTokens == 0 && w.CompletionTokensDetails.ReasoningTokens > 0 {
			out.ReasoningTokens = w.CompletionTokensDetails.ReasoningTokens
		}
		if w.CompletionTokensDetails.AudioTokens > 0 {
			out.AudioTokens += w.CompletionTokensDetails.AudioTokens
		}
	}
	if out.TotalTokens == 0 && (out.PromptTokens > 0 || out.CompletionTokens > 0) {
		out.TotalTokens = out.PromptTokens + out.CompletionTokens
	}
	if out.Source == "" && out.HasReportedTokens() {
		out.Source = UsageSourceProvider
	}
	*u = out
	return nil
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

// inlineImageEstimateBytes 是估算输入 token 时每张内联图片折算的字节数（约 256 token，与 EstimateMessageTokens 一致）。
const inlineImageEstimateBytes = 256 * 3

// promptEstimateBytes 把请求体字节数换算为适合估算输入 token 的有效字节数。
// JSON 结构与文本原样计入；内联 base64 图片（data: URL）的编码串不代表文本 token，
// 若按原始字节数估算，一张几百 KB 的图片会被算成十几万 token，因此每张图片折算为固定小额度。
func promptEstimateBytes(bodyBytes int, messages []Message) int {
	inline, inlineBytes := 0, 0
	for _, m := range messages {
		for _, p := range m.Parts {
			if p.ImageURL != nil && strings.HasPrefix(strings.ToLower(p.ImageURL.URL), "data:") {
				inline++
				inlineBytes += len(p.ImageURL.URL)
			}
		}
	}
	if inline == 0 {
		return bodyBytes
	}
	estimate := bodyBytes - inlineBytes + inline*inlineImageEstimateBytes
	if estimate < 0 {
		return 0
	}
	return estimate
}

// EstimateUsageFromCounts 在 SSE 断流、取消或兼容端点未回报 usage 时执行本地保守估算（RFC §8.4）。
//   - promptBytes 按约 3 字节/token（兼顾中英文与 JSON 包装开销）向上取整估算输入 token；
//   - outputChars / reasoningChars 按约 1.5 字符/token（兼容 CJK 与英文）保守估算输出与思考 token。
func EstimateUsageFromCounts(promptBytes, outputChars, reasoningChars int) Usage {
	if promptBytes < 0 {
		promptBytes = 0
	}
	if outputChars < 0 {
		outputChars = 0
	}
	if reasoningChars < 0 {
		reasoningChars = 0
	}
	promptTok := 0
	if promptBytes > 0 {
		promptTok = int(math.Ceil(float64(promptBytes) / 3.0))
	}
	outTok := 0
	if outputChars > 0 {
		outTok = int(math.Ceil(float64(outputChars) / 1.5))
	}
	reasonTok := 0
	if reasoningChars > 0 {
		reasonTok = int(math.Ceil(float64(reasoningChars) / 1.5))
	}
	compTok := outTok + reasonTok
	return Usage{
		PromptTokens:     promptTok,
		CompletionTokens: compTok,
		TotalTokens:      promptTok + compTok,
		ReasoningTokens:  reasonTok,
		Source:           UsageSourceEstimated,
	}
}

// IncompleteStreamError 包装断流/取消/不完整流式响应错误，同时附带可落账的兜底估算 Usage，
// 保障计费层在异常中断场景仍能准确结算，彻底消除坏账黑洞。
type IncompleteStreamError struct {
	Cause error
	Usage Usage
	// Unconfirmed means the transport cannot establish that the provider processed the request.
	Unconfirmed bool
}

func (e *IncompleteStreamError) Error() string {
	if e == nil || e.Cause == nil {
		return "LLM 流式响应未正常完成"
	}
	return e.Cause.Error()
}

func (e *IncompleteStreamError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// EstimateMessageTokens 粗略估算单条 Message 的 Token 占用（供上下文窗口安全分块使用）。
func EstimateMessageTokens(m Message) int {
	chars := 8 // 角色与结构开销
	if m.Content != nil {
		chars += utf8.RuneCountInString(*m.Content)
	}
	for _, p := range m.Parts {
		chars += utf8.RuneCountInString(p.Text)
		if p.ImageURL != nil {
			chars += 256 // 图片占位估算
		}
	}
	for _, tc := range m.ToolCalls {
		chars += utf8.RuneCountInString(tc.Function.Name) + utf8.RuneCountInString(tc.Function.Arguments)
	}
	return int(math.Ceil(float64(chars) / 1.5))
}

// SplitMessagesForContextWindow 仅在待发送消息总量逼近模型物理 context_window 上限时执行安全分块降级（RFC §8.2）。
// 始终保留首条 system prompt（若存在），绝不对单次正常推理输出施加人为 max_tokens 硬截断。
func SplitMessagesForContextWindow(messages []Message, contextWindowTokens, reserveOutputTokens int) [][]Message {
	if len(messages) == 0 {
		return nil
	}
	if contextWindowTokens <= 0 {
		return [][]Message{messages}
	}
	if reserveOutputTokens < 0 {
		reserveOutputTokens = 0
	}
	budget := contextWindowTokens - reserveOutputTokens
	if budget < 256 {
		budget = 256
	}

	var sysPrefix []Message
	start := 0
	if messages[0].Role == "system" {
		sysPrefix = []Message{messages[0]}
		start = 1
	}
	sysTokens := 0
	for _, m := range sysPrefix {
		sysTokens += EstimateMessageTokens(m)
	}
	bodyBudget := budget - sysTokens
	if bodyBudget < 128 {
		bodyBudget = 128
	}

	// 若整体未超模型物理窗口，原样单批发送，绝不无谓切分。
	totalBody := 0
	for _, m := range messages[start:] {
		totalBody += EstimateMessageTokens(m)
	}
	if totalBody <= bodyBudget {
		return [][]Message{messages}
	}

	var batches [][]Message
	cur := append([]Message(nil), sysPrefix...)
	curTokens := 0
	for _, m := range messages[start:] {
		mt := EstimateMessageTokens(m)
		if curTokens > 0 && curTokens+mt > bodyBudget {
			batches = append(batches, cur)
			cur = append([]Message(nil), sysPrefix...)
			curTokens = 0
		}
		cur = append(cur, m)
		curTokens += mt
	}
	if len(cur) > len(sysPrefix) || len(batches) == 0 {
		batches = append(batches, cur)
	}
	return batches
}
