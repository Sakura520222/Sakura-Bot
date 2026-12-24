// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package botapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebhookSecretVerificationAndAsyncEnqueue(t *testing.T) {
	var gotAccount string
	var gotUpdateID int64

	h := NewWebhookHandler(
		func(_ context.Context, accountID string) (string, bool, error) {
			if accountID == "bot_acc_1" {
				return "super-secret-header-token", true, nil
			}
			return "", false, nil
		},
		func(_ context.Context, accountID string, updateID int64, _ json.RawMessage) error {
			gotAccount = accountID
			gotUpdateID = updateID
			return nil
		},
	)

	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/telegram/bot/{account_id}", h)

	// 1. 缺失或错误的 X-Telegram-Bot-Api-Secret-Token 立即返回 401。
	for _, hdr := range []string{"", "wrong-secret"} {
		req := httptest.NewRequest(http.MethodPost, "/webhooks/telegram/bot/bot_acc_1", strings.NewReader(`{"update_id":100}`))
		if hdr != "" {
			req.Header.Set(HeaderSecretToken, hdr)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("错误密钥 %q 应返回 401，实际 %d", hdr, w.Code)
		}
	}

	// 2. 合法 Secret Header + 合法 Update 异步入队并立即返回 200 OK。
	req := httptest.NewRequest(http.MethodPost, "/webhooks/telegram/bot/bot_acc_1", strings.NewReader(`{"update_id":98765}`))
	req.Header.Set(HeaderSecretToken, "super-secret-header-token")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || gotAccount != "bot_acc_1" || gotUpdateID != 98765 {
		t.Fatalf("合法 Webhook 处理异常: code=%d account=%q updateID=%d", w.Code, gotAccount, gotUpdateID)
	}

	// 3. 未接入异步事件总线时，验签通过的 update 不得回 200：Telegram 会视其为已送达并永久丢弃。
	// 必须返回 503 让 Telegram 重试。
	noBus := NewWebhookHandler(
		func(_ context.Context, accountID string) (string, bool, error) {
			if accountID == "bot_acc_1" {
				return "super-secret-header-token", true, nil
			}
			return "", false, nil
		},
		nil,
	)
	noBusMux := http.NewServeMux()
	noBusMux.Handle("POST /webhooks/telegram/bot/{account_id}", noBus)
	req = httptest.NewRequest(http.MethodPost, "/webhooks/telegram/bot/bot_acc_1", strings.NewReader(`{"update_id":98766}`))
	req.Header.Set(HeaderSecretToken, "super-secret-header-token")
	w = httptest.NewRecorder()
	noBusMux.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("未接入事件总线时必须返回 503 以便 Telegram 重试，实际 %d", w.Code)
	}
}
