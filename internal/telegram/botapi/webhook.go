// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package botapi 提供 3.0 统一 Telegram Bot API Webhook 安全入站处理器（RFC §5.3）：
//   - 统一路由 /webhooks/telegram/bot/{account_id}；
//   - 通过原生 Header X-Telegram-Bot-Api-Secret-Token 执行恒定时间校验（严禁放进 URL Path）；
//   - 仅做基础校验与异步入队后立即返回 200 OK，绝不在请求周期内同步执行耗时 LLM/RPC。
package botapi

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

const (
	// HeaderSecretToken 是 Telegram Bot API 官方 Webhook 密钥请求头。
	HeaderSecretToken = "X-Telegram-Bot-Api-Secret-Token"
	maxWebhookBytes   = 2 * 1024 * 1024 // 2 MiB 安全上限
)

// SecretResolver 按 account_id 查询解密后的预期 Webhook Secret Token。
type SecretResolver func(ctx context.Context, accountID string) (secret string, ok bool, err error)

// UpdateEnqueuer 将经过验签的原始 Telegram Update 投递至异步事件总线或任务队列。
type UpdateEnqueuer func(ctx context.Context, accountID string, updateID int64, rawPayload json.RawMessage) error

var ErrInvalidUpdate = errors.New("invalid Telegram update")

// WebhookHandler 实现防密钥泄漏、恒定时间校验与异步解耦的 Bot Webhook 入口。
type WebhookHandler struct {
	resolveSecret SecretResolver
	enqueue       UpdateEnqueuer
}

// NewWebhookHandler 构造 Bot API Webhook HTTP Handler。
func NewWebhookHandler(resolveSecret SecretResolver, enqueue UpdateEnqueuer) *WebhookHandler {
	return &WebhookHandler{
		resolveSecret: resolveSecret,
		enqueue:       enqueue,
	}
}

// ServeHTTP 处理 POST /webhooks/telegram/bot/{account_id}。
func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	accountID := strings.TrimSpace(r.PathValue("account_id"))
	if accountID == "" {
		http.Error(w, "missing account_id", http.StatusBadRequest)
		return
	}

	gotSecret := r.Header.Get(HeaderSecretToken)
	if gotSecret == "" || h.resolveSecret == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	expectedSecret, ok, err := h.resolveSecret(r.Context(), accountID)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if !ok || expectedSecret == "" || !hmac.Equal([]byte(gotSecret), []byte(expectedSecret)) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	defer r.Body.Close() //nolint:errcheck
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBytes+1))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if len(raw) == 0 || len(raw) > maxWebhookBytes {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}

	var envelope struct {
		UpdateID int64 `json:"update_id"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.UpdateID <= 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// 未接入异步事件总线时不能回 200：Telegram 会把该 update 视为已送达并永久丢弃，造成静默丢消息。
	// 返回 503 让 Telegram 按退避策略重试，直到事件总线接线完成。
	if h.enqueue == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if err := h.enqueue(r.Context(), accountID, envelope.UpdateID, json.RawMessage(raw)); err != nil {
		if errors.Is(err, ErrInvalidUpdate) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true}`))
}
