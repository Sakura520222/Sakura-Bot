// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestManagedAppealUnbanUsesCurrentPermissionsAndBan(t *testing.T) {
	const mainToken, customToken = "101:main", "202:custom"
	const applicant, reviewer, group = 30, 42, -1002000000020
	now := time.Now().Unix()
	future := now + 3600
	cases := []struct {
		name, token, action, botStatus, reviewerStatus, banStatus string
		botCanRestrict, reviewCanRestrict                         bool
		recordedBan, telegramBan                                  int64
		result                                                    string
		mutations                                                 int32
		unbanError                                                int
		retry                                                     bool
		missingUser                                               int64
	}{
		{name: "main approves", token: mainToken, action: "approve", botCanRestrict: true, reviewCanRestrict: true, mutations: 1},
		{name: "custom approves timed ban", token: customToken, action: "approve", botCanRestrict: true, reviewCanRestrict: true, recordedBan: future, telegramBan: future, mutations: 1},
		{name: "reviewer lost ban permission", token: mainToken, action: "approve", botCanRestrict: true, result: "permission_revoked"},
		{name: "bot rights revoked", token: mainToken, action: "approve", reviewCanRestrict: true, result: "bot_permission_revoked"},
		{name: "reviewer left group", token: mainToken, action: "reject", reviewerStatus: "left", result: "permission_revoked"},
		{name: "bot removed from group", token: customToken, action: "more", botStatus: "left", result: "bot_permission_revoked"},
		{name: "owner response missing user", token: mainToken, action: "approve", botCanRestrict: true, reviewerStatus: "creator", missingUser: reviewer, result: "permission_revoked"},
		{name: "ban response missing user", token: mainToken, action: "approve", botCanRestrict: true, reviewCanRestrict: true, missingUser: applicant, result: "telegram_ban_unavailable"},
		{name: "ban target no longer banned", token: mainToken, action: "approve", botCanRestrict: true, reviewCanRestrict: true, banStatus: "left", result: "ban_changed"},
		{name: "replacement ban", token: customToken, action: "approve", botCanRestrict: true, reviewCanRestrict: true, telegramBan: future, result: "ban_changed"},
		{name: "expired ban", token: customToken, action: "approve", botCanRestrict: true, reviewCanRestrict: true, recordedBan: now - 1, telegramBan: now - 1, result: "ban_changed"},
		{name: "reject preserves ban", token: customToken, action: "reject"},
		{name: "ask for more preserves ban", token: mainToken, action: "more"},
		{name: "lost unban confirmation", token: customToken, action: "approve", botCanRestrict: true, reviewCanRestrict: true, mutations: 1, unbanError: 502, result: "telegram_unban_unconfirmed"},
		{name: "explicit flood wait allows retry", token: mainToken, action: "approve", botCanRestrict: true, reviewCanRestrict: true, mutations: 1, unbanError: 429, retry: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bot, _ := tg.BotIDFromToken(c.token)
			var writes atomic.Int32
			telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				prefix := "/bot" + c.token + "/"
				if !strings.HasPrefix(r.URL.Path, prefix) {
					t.Error("incorrect Bot used for Telegram request")
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var input struct {
					Chat       int64 `json:"chat_id"`
					User       int64 `json:"user_id"`
					OnlyBanned bool  `json:"only_if_banned"`
				}
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Chat != group {
					t.Errorf("incorrect Telegram group or payload: %+v %v", input, err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch strings.TrimPrefix(r.URL.Path, prefix) {
				case "getChatMember":
					status, isBot, canRestrict := "", input.User == bot, false
					switch input.User {
					case bot:
						status, canRestrict = c.botStatus, c.botCanRestrict
					case reviewer:
						status, canRestrict = c.reviewerStatus, c.reviewCanRestrict
					case applicant:
						status = c.banStatus
						if status == "" {
							status = "kicked"
						}
					default:
						t.Errorf("unexpected member lookup: %d", input.User)
					}
					if status == "" {
						status = "administrator"
					}
					if input.User == c.missingUser {
						fmt.Fprintf(w, `{"ok":true,"result":{"status":%q,"user":null,"until_date":%d}}`, status, c.telegramBan)
						return
					}
					fmt.Fprintf(w, `{"ok":true,"result":{"status":%q,"user":{"id":%d,"is_bot":%t},"can_restrict_members":%t,"until_date":%d}}`,
						status, input.User, isBot, canRestrict, c.telegramBan)
				case "unbanChatMember":
					writes.Add(1)
					if input.User != applicant || !input.OnlyBanned {
						t.Errorf("unsafe unban payload: %+v", input)
					}
					if c.unbanError != 0 {
						w.WriteHeader(c.unbanError)
						fmt.Fprintf(w, `{"ok":false,"error_code":%d}`, c.unbanError)
						return
					}
					fmt.Fprint(w, `{"ok":true,"result":true}`)
				default:
					t.Error("unexpected Telegram method")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer telegram.Close()
			server := &Server{deps: Deps{DirectBotAPI: tg.NewDirectBotAPI(tg.WithDirectBaseURL(telegram.URL))}}
			outcome, possiblyApplied, err := server.applyManagedAppeal(t.Context(), group, managedBotBinding{id: bot, token: c.token},
				managedguard.AppealReview{TelegramActor: reviewer, Action: c.action},
				managedguard.Appeal{User: applicant, BanUntil: c.recordedBan})
			if (err != nil) != c.retry || outcome != c.result || writes.Load() != c.mutations ||
				possiblyApplied != (c.mutations > 0 && !c.retry) {
				t.Fatalf("outcome %q, mutations %d, possibly applied %v, error %v", outcome, writes.Load(), possiblyApplied, err)
			}
		})
	}
}

func TestManagedAppealStartURLRequiresReadyAssignedBot(t *testing.T) {
	chat := tenant.ManagedChat{ID: strings.Repeat("a", 32)}
	bot := managedBotBinding{id: 42, username: "Example_bot", accountID: "custom"}
	if got := managedAppealStartURL(chat, bot); got != "" {
		t.Fatal("advertised a Custom Bot that cannot receive ban updates")
	}
	bot.appealUpdatesVersion = 1
	if got := managedAppealStartURL(chat, bot); got != "https://t.me/Example_bot?start="+managedguard.ManagedAppealStartPrefix+chat.ID {
		t.Fatalf("incorrect private intake link: %q", got)
	}
	bot.username = "Example_bot/evil"
	if got := managedAppealStartURL(chat, bot); got != "" {
		t.Fatal("unsafe Bot username used in link")
	}
}
