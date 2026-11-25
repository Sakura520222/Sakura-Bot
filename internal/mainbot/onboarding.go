// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"

	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type chatOnboarding struct {
	store  *tenantstore.OnboardingService
	api    *tg.DirectBotAPI
	botID  int64
	token  string
	locale func() string
	logger *slog.Logger
}

func (o *chatOnboarding) handleStart(ctx context.Context, msg *mtproto.IncomingMessage) bool {
	if !msg.IsPrivate || msg.IsOut || msg.ChatID <= 0 || msg.SenderID != msg.ChatID ||
		msg.SenderChatID != 0 || msg.Sender.IsBot || msg.ViaBotID != 0 || msg.FwdFrom != nil {
		return false
	}
	args := strings.Fields(msg.Text)
	if len(args) != 2 || args[0] != "/start" || !strings.HasPrefix(args[1], tenantstore.BindTokenPrefix) {
		return false
	}

	picker, err := o.store.OpenPicker(ctx, o.botID, msg.SenderID, args[1])
	if err != nil {
		if errors.Is(err, tenantstore.ErrInvalidBindChallenge) {
			o.send(ctx, msg.ChatID, i18n.TLang(o.locale(), "onboarding.telegram.invalid", nil), nil)
		} else {
			o.logger.Warn("读取 Telegram 绑定请求失败")
			o.send(ctx, msg.ChatID, i18n.TLang(o.locale(), "onboarding.telegram.retry", nil), nil)
		}
		return true
	}
	text, markup := botapi.PickerReply(picker)
	o.send(ctx, msg.ChatID, text, markup)
	return true
}

func (o *chatOnboarding) recordSelection(ctx context.Context, ev mtproto.ChatSharedEvent) {
	if _, err := o.store.RecordChatSelection(ctx, o.botID, ev.TelegramUserID, ev.RequestID, ev.TelegramChatID); err != nil {
		o.logger.Warn("保存 Telegram 绑定回执失败")
	}
}

func (o *chatOnboarding) send(ctx context.Context, chatID int64, text string, markup any) {
	_, err := o.api.SendMessage(ctx, o.token, tg.DirectSendMessageParams{
		ChatID: chatID, Text: text, ReplyMarkup: markup, DisableWebPagePreview: true,
	})
	if err != nil && ctx.Err() == nil {
		o.logger.Warn("发送 Telegram 绑定提示失败")
	}
}
