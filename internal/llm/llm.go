// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package llm 实现手写 net/http 的 OpenAI 兼容流式客户端（设计文档 §6.1）。
//
// /chat/completions 请求统一使用 SSE，调用方可以逐片消费或等待聚合后的结果。
// 通过 bufio.Scanner 解析 SSE 的 data: 行与 [DONE] 终止标记。连接超时 30s、响应头 60s、
// 空闲读 120s（LLM 长思考间隙）。
//
// 运行时配置（key/baseURL/model）每次请求都经 AIConfigProvider 重新获取，
// 复刻 core/config/ai_runtime.py::effective_ai_config 的热更新语义。
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"
)

// 超时常量（设计 §6.1：连接 30s / 响应头 60s / 空闲读 120s）。
const (
	DefaultDialTimeout        = 30 * time.Second
	DefaultResponseHdrTimeout = 60 * time.Second
	DefaultIdleReadTimeout    = 120 * time.Second

	// maxScanTokenSize 单行 data 载荷上限：4MB，防止异常超长行撑爆内存。
	maxScanTokenSize = 4 << 20
)

// AIConfig 每请求生效的 AI 运行时配置三元组。
// 对齐 core/config/ai_runtime.py::AIConnectionSettings。
type AIConfig struct {
	APIKey          string
	BaseURL         string
	Model           string
	SupportsVision  bool
	ReasoningEffort string
}

// AIConfigProvider 由消费方（main 装配）注入的窄接口：客户端在每次
// StreamChat 前调用，复刻 ai_client.py::get_ai_runtime 的"每请求取
// 运行时配置"语义。实现方通常是 internal/config 的 EffectiveAIConfig。
type AIConfigProvider interface {
	EffectiveAIConfig() AIConfig
}

// AIConfigFunc 让普通函数直接充当 AIConfigProvider 的适配器。
type AIConfigFunc func() AIConfig

// EffectiveAIConfig 实现 AIConfigProvider。
func (f AIConfigFunc) EffectiveAIConfig() AIConfig { return f() }

// Client 手写 SSE 的 OpenAI 兼容流式客户端。零值不可用，须经 NewClient 构造。
// 非并发安全的使用约束仅作用于 Stream 迭代；Client 本身可并发复用。
type Client struct {
	provider AIConfigProvider
	http     *http.Client
	logger   *slog.Logger
	idle     time.Duration
}

// Option 是 Client 的构造选项。
type Option func(*Client)

// WithHTTPClient 替换底层 http.Client（测试注入自定义 Transport 用）。
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithLogger 注入 slog 日志器；缺省为 slog.Default()。
func WithLogger(l *slog.Logger) Option { return func(c *Client) { c.logger = l } }

// WithIdleReadTimeout 调整空闲读超时（缺省 DefaultIdleReadTimeout=120s；
// 仅测试注入小值用，生产保持默认对齐设计）。
func WithIdleReadTimeout(d time.Duration) Option { return func(c *Client) { c.idle = d } }

// WithResponseHeaderTimeout overrides the header wait on a cloned transport.
func WithResponseHeaderTimeout(d time.Duration) Option {
	return func(c *Client) {
		if transport, ok := c.http.Transport.(*http.Transport); ok {
			cloned := transport.Clone()
			cloned.ResponseHeaderTimeout = d
			client := *c.http
			client.Transport = cloned
			c.http = &client
		}
	}
}

// NewClient 构造客户端。provider 不可为 nil。
func NewClient(provider AIConfigProvider, opts ...Option) *Client {
	transport := &http.Transport{
		// 连接超时 30s
		DialContext: (&net.Dialer{Timeout: DefaultDialTimeout}).DialContext,
		// 响应头超时 60s（连接建立后等待服务端返回响应头）
		ResponseHeaderTimeout: DefaultResponseHdrTimeout,
	}
	c := &Client{
		provider: provider,
		http:     &http.Client{Transport: transport},
		logger:   slog.Default(),
		idle:     DefaultIdleReadTimeout,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// APIError 非 200 响应错误。
type APIError struct {
	StatusCode int
	Body       string
}

// Error 实现 error。
func (e *APIError) Error() string {
	return fmt.Sprintf("LLM API 返回非 200 状态 %d: %s", e.StatusCode, e.Body)
}

// BeforeSendError reports rejection by a completion request's BeforeSend hook.
type BeforeSendError struct {
	Cause error
}

func (e *BeforeSendError) Error() string {
	return fmt.Sprintf("LLM 请求在发送前被拒绝: %v", e.Cause)
}

func (e *BeforeSendError) Unwrap() error { return e.Cause }

// StreamChat 发起一次 /chat/completions 流式请求（设计 §6.1）。
//
// 配置（key/baseURL/model）在本次调用开始时经 provider 重新获取。
// 成功返回 *Stream；非 200 返回 *APIError；网络/协议错误返回包装后的 error。
// 调用方须在消费完毕后 defer stream.Close()。
func (c *Client) StreamChat(ctx context.Context, req ChatRequest) (*Stream, error) {
	return c.openChatStream(ctx, CompleteRequest{
		Messages: req.Messages, Tools: req.Tools, ToolChoice: req.ToolChoice, Temperature: &req.Temperature,
	}, false, 0)
}

func (c *Client) openChatStream(ctx context.Context, req CompleteRequest, includeUsage bool, maxBodyBytes int64) (*Stream, error) {
	// The stream owns a cancellable context so an idle response cannot stick
	// inside a blocking body read.
	reqCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(c.idle, cancel)
	resp, model, promptBytes, err := c.openChatResponse(reqCtx, req, true, includeUsage)
	if err != nil {
		timer.Stop()
		cancel()
		return nil, err
	}
	var bodyReader io.Reader = resp.Body
	if maxBodyBytes > 0 {
		bodyReader = io.LimitReader(bodyReader, maxBodyBytes)
	}
	return &Stream{
		ctx: reqCtx, cancel: cancel, timer: timer, idle: c.idle, resp: resp,
		scanner: bufioScanner(&idleReader{r: bodyReader, timer: timer, idle: c.idle}),
		result:  CompleteResponse{Model: model}, promptBytes: promptBytes,
	}, nil
}

func (c *Client) openChatResponse(ctx context.Context, req CompleteRequest, stream, includeUsage bool) (*http.Response, string, int, error) {
	cfg, pinned := PinnedConfig(ctx)
	if !pinned {
		cfg = c.provider.EffectiveAIConfig()
	}
	for _, message := range req.Messages {
		for _, part := range message.Parts {
			if part.Type == "image_url" && !cfg.SupportsVision {
				return nil, "", 0, fmt.Errorf("assistant model does not support images")
			}
		}
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		return nil, "", 0, fmt.Errorf("LLM base_url 未配置")
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(cfg.Model)
	}
	var options *streamOptions
	if stream && includeUsage {
		options = &streamOptions{IncludeUsage: true}
	}

	body, err := json.Marshal(chatRequestWire{
		Model:           model,
		Messages:        req.Messages,
		Tools:           req.Tools,
		ToolChoice:      req.ToolChoice,
		Temperature:     req.Temperature,
		MaxTokens:       req.MaxTokens,
		ResponseFormat:  req.ResponseFormat,
		ReasoningEffort: cfg.ReasoningEffort,
		Stream:          stream,
		StreamOptions:   options,
	})
	if err != nil {
		return nil, "", 0, fmt.Errorf("编码 LLM 请求失败: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, "", 0, fmt.Errorf("构造 LLM 请求失败: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	if req.ClientRequestID != "" {
		httpReq.Header.Set("X-Client-Request-Id", req.ClientRequestID)
	}

	var written atomic.Bool
	httpReq = httpReq.WithContext(httptrace.WithClientTrace(httpReq.Context(), &httptrace.ClientTrace{
		WroteHeaders: func() { written.Store(true) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				written.Store(true)
			}
		},
	}))
	if req.BeforeSend != nil {
		if err := req.BeforeSend(ctx); err != nil {
			return nil, "", 0, &BeforeSendError{Cause: err}
		}
	}
	resp, err := c.http.Do(httpReq)
	promptBytes := promptEstimateBytes(len(body), req.Messages)
	if err != nil {
		if written.Load() {
			return nil, "", 0, &IncompleteStreamError{Cause: err, Unconfirmed: true, Usage: EstimateUsageFromCounts(promptBytes, 0, 0)}
		}
		return nil, "", 0, fmt.Errorf("LLM 请求失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, "", 0, &APIError{StatusCode: resp.StatusCode, Body: redactSecret(string(snippet), cfg.APIKey)}
	}
	return resp, model, promptBytes, nil
}
