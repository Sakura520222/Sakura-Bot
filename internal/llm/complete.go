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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/contracts"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
)

// 模型列表与连接测试默认超时（对齐 core/web_api/routes/ai_profiles.py:158,188）。
const (
	DefaultListModelsTimeout     = 15 * time.Second
	DefaultTestConnectionTimeout = 20 * time.Second
	maxCompleteBodyBytes         = 32 << 20 // 32MiB 响应上限
)

var ErrIncompleteCompletion = errors.New("非流式模型响应不完整")

// ResponseFormat 控制输出格式（如 {"type":"json_object"}）。
type ResponseFormat struct {
	Type       string          `json:"type"`
	JSONSchema json.RawMessage `json:"json_schema,omitempty"`
}

// CompleteRequest /chat/completions 请求参数。
// Temperature 与 MaxTokens 使用指针：nil 时在请求 JSON 中完全省略字段，
// 显式传 0（如 Float64(0)）时原样编码为 0，对齐 summary_pipeline.py 与 JSON 分类器调用语义。
type CompleteRequest struct {
	// SingleAttempt disables compatibility resubmission for durable autonomous jobs.
	SingleAttempt bool `json:"-"`
	// NonStreaming requests a single JSON completion for compatible recoveries.
	NonStreaming    bool            `json:"-"`
	ClientRequestID string          `json:"-"`
	Model           string          `json:"model,omitempty"`
	Messages        []Message       `json:"messages"`
	Temperature     *float64        `json:"temperature,omitempty"`
	MaxTokens       *int            `json:"max_tokens,omitempty"`
	ResponseFormat  *ResponseFormat `json:"response_format,omitempty"`
	Tools           json.RawMessage `json:"tools,omitempty"`
	ToolChoice      string          `json:"tool_choice,omitempty"`

	// BeforeSend runs synchronously before each outbound completion attempt.
	BeforeSend func(context.Context) error `json:"-"`
	// OnProgress runs synchronously for each fragment containing text.
	OnProgress func(context.Context, CompletionProgress) error `json:"-"`
}

// CompletionProgress reports cumulative Unicode character counts without retaining reasoning text.
type CompletionProgress struct {
	ReceivedChars int // Visible content plus reasoning.
	OutputChars   int // Visible content only.
}

// CompleteResponse /chat/completions 解析结果。
type CompleteResponse struct {
	ID           string     `json:"id"`
	Model        string     `json:"model"`
	Content      string     `json:"content"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	FinishReason string     `json:"finish_reason"`
	Usage        Usage      `json:"usage"`
}

// Float64 构造 float64 指针（用于 CompleteRequest.Temperature）。
func Float64(v float64) *float64 { return &v }

// Int 构造 int 指针（用于 CompleteRequest.MaxTokens）。
func Int(v int) *int { return &v }

// PurposeConfigProvider 抽象按用途（purpose）读取运行时 AI 配置的提供方，
// 同时兼容返回 llm.AIConfig 的接口与返回 contracts.AIConf 的 *config.Config。
type PurposeConfigProvider[C AIConfig | contracts.AIConf] interface {
	EffectiveAIConfig(purposes ...string) C
}

// NewPurposeClient 构造绑定指定用途（如 "summary"、"poll"、"wiki"、"guard"）的 LLM 客户端。
// 每次调用 StreamChat / CompleteChat 时均重新读取该用途的最新生效配置。
func NewPurposeClient[C AIConfig | contracts.AIConf, P PurposeConfigProvider[C]](cfg P, purpose string, opts ...Option) *Client {
	provider := AIConfigFunc(func() AIConfig {
		raw := any(cfg.EffectiveAIConfig(purpose))
		switch v := raw.(type) {
		case AIConfig:
			return v
		case contracts.AIConf:
			return AIConfig{
				APIKey:          v.APIKey,
				BaseURL:         v.BaseURL,
				Model:           v.Model,
				SupportsVision:  v.SupportsVision,
				ReasoningEffort: v.ReasoningEffort,
			}
		default:
			return AIConfig{}
		}
	})
	return NewClient(provider, opts...)
}

type chatRequestWire struct {
	Model           string          `json:"model"`
	Messages        []Message       `json:"messages"`
	Temperature     *float64        `json:"temperature,omitempty"`
	MaxTokens       *int            `json:"max_tokens,omitempty"`
	ResponseFormat  *ResponseFormat `json:"response_format,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty"`
	Tools           json.RawMessage `json:"tools,omitempty"`
	ToolChoice      string          `json:"tool_choice,omitempty"`
	Stream          bool            `json:"stream"`
	StreamOptions   *streamOptions  `json:"stream_options,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// CompleteChat collects a chat completion from the shared client.
// It returns no partial response when the stream breaks or omits its terminal metadata.
func (c *Client) CompleteChat(ctx context.Context, req CompleteRequest) (*CompleteResponse, error) {
	if _, pinned := PinnedConfig(ctx); !pinned {
		ctx = WithConfig(ctx, c.provider.EffectiveAIConfig())
	}
	if req.NonStreaming {
		return c.completeChatJSON(ctx, req)
	}
	stream, err := c.openChatStream(ctx, req, true, maxCompleteBodyBytes)
	var beforeSendErr *BeforeSendError
	var apiErr *APIError
	if !req.SingleAttempt && !errors.As(err, &beforeSendErr) && errors.As(err, &apiErr) &&
		(apiErr.StatusCode == http.StatusBadRequest || apiErr.StatusCode == http.StatusUnprocessableEntity) {
		body := strings.ToLower(apiErr.Body)
		if strings.Contains(body, "stream_options") || strings.Contains(body, "include_usage") {
			stream, err = c.openChatStream(ctx, req, false, maxCompleteBodyBytes)
		}
	}
	if err != nil {
		return nil, err
	}
	defer stream.Close()

	var content strings.Builder
	toolCalls := make(map[int]*ToolCallSlot)
	var progress CompletionProgress
	for {
		delta, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, stream.interruption(err)
		}
		for _, call := range delta.ToolCalls {
			AccumulateToolCall(toolCalls, call)
		}
		content.WriteString(delta.Content)
		if req.OnProgress != nil && (delta.Content != "" || delta.reasoningChars > 0) {
			visible := utf8.RuneCountInString(delta.Content)
			progress.OutputChars += visible
			progress.ReceivedChars += visible + delta.reasoningChars
			if err := req.OnProgress(stream.ctx, progress); err != nil {
				return nil, stream.interruption(err)
			}
		}
	}

	result := stream.result
	result.Usage = stream.EffectiveUsage()
	result.FinishReason = stream.Diagnostics().FinishReason
	if stream.Diagnostics().MalformedChunks > 0 || result.FinishReason == "" || result.FinishReason == "unknown" {
		return nil, stream.interruption(fmt.Errorf("LLM 流式响应不完整（finish_reason=%q）", result.FinishReason))
	}
	result.Content = content.String()
	if len(toolCalls) > 0 {
		result.ToolCalls = MaterializeToolCalls(toolCalls)
	}
	return &result, nil
}

func (c *Client) completeChatJSON(ctx context.Context, req CompleteRequest) (*CompleteResponse, error) {
	resp, model, promptBytes, err := c.openChatResponse(ctx, req, false, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCompleteBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrIncompleteCompletion, err)
	}
	if len(body) > maxCompleteBodyBytes {
		return nil, fmt.Errorf("%w: 响应超过大小上限", ErrIncompleteCompletion)
	}
	var response struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Usage   Usage  `json:"usage"`
		Choices []struct {
			Index        int    `json:"index"`
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string     `json:"content"`
				Reasoning string     `json:"reasoning_content"`
				ToolCalls []ToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("%w: JSON 未完整返回", ErrIncompleteCompletion)
	}
	if response.Model != "" {
		model = response.Model
	}
	for _, choice := range response.Choices {
		if choice.Index != 0 {
			continue
		}
		reason := strings.TrimSpace(choice.FinishReason)
		if reason == "" || reason == "unknown" {
			break
		}
		usage := response.Usage
		if !usage.HasReportedTokens() {
			usage = EstimateUsageFromCounts(promptBytes, utf8.RuneCountInString(choice.Message.Content), utf8.RuneCountInString(choice.Message.Reasoning))
		} else {
			usage.Source = UsageSourceProvider
		}
		return &CompleteResponse{
			ID: response.ID, Model: model, Content: choice.Message.Content, ToolCalls: choice.Message.ToolCalls,
			FinishReason: reason, Usage: usage,
		}, nil
	}
	return nil, fmt.Errorf("%w: 缺少可用结果或结束原因", ErrIncompleteCompletion)
}

// ListModels 请求 GET {baseURL}/models（15s 超时），返回去重且升序排列的合法模型 ID 列表
// （对齐 core/web_api/routes/ai_profiles.py:153-165, 314-332）。
func ListModels(ctx context.Context, baseURL, apiKey string, httpClient *http.Client) ([]string, error) {
	return listModelsWithTimeout(ctx, baseURL, apiKey, httpClient, DefaultListModelsTimeout)
}

func listModelsWithTimeout(ctx context.Context, baseURL, apiKey string, httpClient *http.Client, timeout time.Duration) ([]string, error) {
	cleanBase, err := validateEndpointBaseURL(baseURL)
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cleanBase+"/models", nil)
	if err != nil {
		return nil, fmt.Errorf("构造模型列表请求失败")
	}
	httpReq.Header.Set("Accept", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	cli := httpClient
	if cli == nil {
		cli = &http.Client{Timeout: timeout}
	}

	resp, err := cli.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("获取模型列表请求失败")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &APIError{StatusCode: resp.StatusCode, Body: redactSecret(string(snippet), apiKey)}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("读取模型列表响应失败")
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("解析模型列表 JSON 失败")
	}

	seen := make(map[string]struct{}, len(parsed.Data))
	out := make([]string, 0, len(parsed.Data))
	for _, item := range parsed.Data {
		if !isSafeModelID(item.ID) {
			continue
		}
		if _, exists := seen[item.ID]; exists {
			continue
		}
		seen[item.ID] = struct{}{}
		out = append(out, item.ID)
	}
	sort.Strings(out)
	return out, nil
}

// TestConnection 执行 AI 档案/厂商测试（20s 超时，对齐 ai_profiles.py:168-199, 334-359）：
//   - kind == "connection"：调用 GET {baseURL}/models 验证连通与鉴权；
//   - kind == "call"：发送最小 1-token CompleteChat 请求验证模型调用权限。
func TestConnection(ctx context.Context, baseURL, apiKey, model, kind string, httpClient *http.Client) error {
	cleanBase, err := validateEndpointBaseURL(baseURL)
	if err != nil {
		return err
	}

	reqCtx, cancel := context.WithTimeout(ctx, DefaultTestConnectionTimeout)
	defer cancel()

	switch kind {
	case "connection":
		_, err := listModelsWithTimeout(reqCtx, cleanBase, apiKey, httpClient, DefaultTestConnectionTimeout)
		return err
	case "call":
		if hasControlChars(model) || utf8.RuneCountInString(model) > 256 {
			return fmt.Errorf("无效的模型名称")
		}
		trimmedModel := strings.TrimSpace(model)
		if trimmedModel == "" {
			return fmt.Errorf("模型调用测试必须指定模型 ID")
		}
		var opts []Option
		if httpClient != nil {
			opts = append(opts, WithHTTPClient(httpClient))
		}
		cli := NewClient(AIConfigFunc(func() AIConfig {
			return AIConfig{
				APIKey:  apiKey,
				BaseURL: cleanBase,
				Model:   trimmedModel,
			}
		}), opts...)
		_, err := cli.CompleteChat(reqCtx, CompleteRequest{
			Model: trimmedModel,
			Messages: []Message{
				{Role: "user", Content: Str("Reply with only OK.")},
			},
			MaxTokens: Int(1),
		})
		return err
	default:
		return fmt.Errorf("不支持的测试类型: %q", kind)
	}
}

func validateEndpointBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 2048 || hasControlChars(trimmed) {
		return "", fmt.Errorf("无效的 HTTP(S) 服务地址")
	}
	u, err := netpolicy.ParseHTTPURL(trimmed)
	if err != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("无效的 HTTP(S) 服务地址")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func isSafeModelID(id string) bool {
	if id == "" || strings.TrimSpace(id) != id || utf8.RuneCountInString(id) > 256 {
		return false
	}
	return !hasControlChars(id)
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 32 || r == 127 {
			return true
		}
	}
	return false
}

func redactSecret(text, secret string) string {
	if secret != "" && len(secret) >= 4 {
		return strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	return text
}
