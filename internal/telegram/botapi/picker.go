// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botapi

import (
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-telegram/bot/models"
)

// PickerReply renders the same rights and request IDs for both Telegram transports.
func PickerReply(picker tenantstore.BindPicker) (string, any) {
	selected, prompt := "onboarding.telegram.selected", "onboarding.telegram.select"
	if picker.CustomBot {
		selected, prompt = "custom.picker_selected", "custom.picker_prompt"
	}
	if picker.Selected {
		return i18n.TLang(picker.Locale, selected, nil), nil
	}

	groupRights := tg.CommunityChatAdminRights(false)
	channelRights := tg.CommunityChatAdminRights(true)
	keyboard := models.ReplyKeyboardMarkup{
		ResizeKeyboard: true, OneTimeKeyboard: true,
		Keyboard: [][]models.KeyboardButton{{
			{
				Text: i18n.TLang(picker.Locale, "onboarding.telegram.group", nil),
				RequestChat: &models.KeyboardButtonRequestChat{
					RequestID: picker.RequestID, UserAdministratorRights: groupRights, BotAdministratorRights: groupRights,
				},
			},
			{
				Text: i18n.TLang(picker.Locale, "onboarding.telegram.channel", nil),
				RequestChat: &models.KeyboardButtonRequestChat{
					RequestID: -picker.RequestID, ChatIsChannel: true, UserAdministratorRights: channelRights, BotAdministratorRights: channelRights,
				},
			},
		}},
	}
	text := i18n.TLang(picker.Locale, prompt, map[string]string{
		"tenant": picker.TenantName, "community": picker.CommunityName,
	})
	return text + "\n\n" + i18n.TLang(picker.Locale, "onboarding.telegram.permissions", nil), keyboard
}
