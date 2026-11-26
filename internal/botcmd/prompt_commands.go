// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botcmd

import (
	"context"
	"fmt"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

func (r *Router) isSaaS() bool {
	return r.deps.Config != nil && r.deps.Config.IsSaaSMode()
}

func (r *Router) replyModelCatalog(ctx context.Context, bot mtproto.Messenger, msg *mtproto.IncomingMessage, replyTo int) {
	r.reply(ctx, bot, msg.ChatID, replyTo, menuLabel(ctx,
		"请在 WebUI 的「模型与提示词」中配置模型和供应商。",
		"Configure models and providers in Models & Prompts in the WebUI."))
}

func menuPrompt(command string) (config.PromptType, bool) {
	switch command {
	case "setprompt":
		return config.PromptSummary, true
	case "setpollprompt":
		return config.PromptPoll, true
	}
	return "", false
}

func promptEntryText(ctx context.Context, kind config.PromptType) string {
	if kind == config.PromptPoll {
		return i18n.Text(ctx, "poll_prompt.enter_new", nil)
	}
	return i18n.Text(ctx, "prompt.enter_new", nil)
}

func (r *Router) savePromptInput(ctx context.Context, bot mtproto.Messenger, msg *mtproto.IncomingMessage, kind config.PromptType, text string) {
	if r.deps.Config == nil {
		return
	}
	if err := r.deps.Config.SavePrompt(kind, text); err != nil {
		mtproto.NoteWebhookError(ctx, err)
		r.deps.Logger.Warn("主 Bot 提示词保存失败", "type", fmt.Sprintf("%T", err))
		r.reply(ctx, bot, msg.ChatID, msg.ID, menuLabel(ctx, "提示词保存失败，请稍后重试。", "Prompt could not be saved. Try again shortly."))
		return
	}
	key := "prompt.updated"
	if kind == config.PromptPoll {
		key = "poll_prompt.updated"
	}
	r.reply(ctx, bot, msg.ChatID, msg.ID, i18n.Text(ctx, key, nil))
}
