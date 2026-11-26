package mainbot

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/runtimeconfig"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func originalQueue(cfg *config.Config, db *database.PlatformDB, bot int64, g *legacyOwnership, api *tg.DirectBotAPI) (*originalwebhook.Queue, error) {
	keys, err := runtimeconfig.KeyRing(cfg, true)
	if err != nil {
		return nil, errors.New("original main Bot queue requires a valid shared key ring")
	}
	return originalwebhook.New(db, bot, keys, originalwebhook.Policy{
		Admin: func(id int64) bool { return slices.Contains(cfg.AdminIDs(), id) },
		Guard: func(chat int64) bool {
			p, e := guard.ParseGuardConfig(cfg.RawSnapshot())
			if e != nil {
				return false
			}
			v := p.Groups[strconv.FormatInt(chat, 10)]
			return v.Enabled
		},
		Unbound: func(ctx context.Context, ev mtproto.WebhookEvent, verify bool) (bool, error) {
			if g == nil || g.requireBinding {
				return false, nil
			}
			g.refresh(cfg)
			if ev.Username != "" {
				alias := strings.ToLower(strings.TrimPrefix(ev.Username, "@"))
				g.mu.RLock()
				_, configured := g.aliases[alias]
				g.mu.RUnlock()
				if configured {
					var known sql.NullInt64
					var n, bad int
					err := db.Raw().QueryRowContext(ctx, "SELECT MIN(telegram_chat_id),COUNT(DISTINCT telegram_chat_id),COALESCE(SUM(status NOT IN ('linked','identified')),0) FROM channel_id_migration_map WHERE tenant_id=? AND username_alias=?", tenant.DefaultTenantID, alias).Scan(&known, &n, &bad)
					if err != nil {
						return false, err
					}
					if bad == 0 && n <= 1 && (!known.Valid || known.Int64 == ev.ChatID) {
						g.observe(ev.ChatID, alias)
					}
				}
			}
			if g.unbound(ctx, ev.ChatID) {
				return true, nil
			}
			// An ordinary comment often has no forward header. Share the
			// verified discussion link with the receiver and original workers.
			var source int64
			var until int64
			e := db.Raw().QueryRowContext(ctx, "SELECT source_chat,expires_at FROM original_main_discussions WHERE tenant_id=? AND bot_id=? AND chat_id=?", tenant.DefaultTenantID, bot, ev.ChatID).Scan(&source, &until)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return false, e
			}
			old := source
			if m := ev.Message; m != nil && m.IsSupergroup && m.FwdFrom != nil && m.FwdFrom.ChannelPost > 0 && m.FwdFrom.FromID < 0 {
				source = m.FwdFrom.FromID
			}
			if source == 0 || source == ev.ChatID || !g.allow(ctx, source) {
				return false, nil
			}
			if source != old || until <= time.Now().Unix() {
				if !verify {
					// Capture may pin a possible original discussion as encrypted
					// work. Its asset is still empty, so typed hosted routing
					// cannot treat it as an owned channel.
					return true, nil
				}
				if api == nil {
					return false, nil
				}
				call, done := context.WithTimeout(ctx, 4*time.Second)
				info, e := api.GetChat(call, cfg.TelegramBotToken(), source)
				done()
				if e != nil {
					return false, e
				}
				if info == nil || info.ID != source || info.LinkedChatID != ev.ChatID {
					return false, nil
				}
				_, e = db.Raw().ExecContext(ctx, `INSERT INTO original_main_discussions(bot_id,tenant_id,chat_id,source_chat,expires_at)
 VALUES(?,?,?,?,?) ON DUPLICATE KEY UPDATE source_chat=VALUES(source_chat),expires_at=VALUES(expires_at)`, bot, tenant.DefaultTenantID, ev.ChatID, source, time.Now().Add(5*time.Minute).Unix())
				if e != nil {
					return false, e
				}
			}
			g.link(ctx, source, ev.ChatID)
			return g.unbound(ctx, ev.ChatID), nil
		},
	}), nil
}
func prepareOriginalReceiver(ctx context.Context, cfg *config.Config, db *database.PlatformDB, g *legacyOwnership, api *tg.DirectBotAPI) (*originalwebhook.Queue, error) {
	if err := cfg.ValidateMainTransport(); err != nil {
		return nil, err
	}
	if !cfg.IsSaaSMode() {
		return nil, nil
	}
	id, ok := tg.BotIDFromToken(cfg.TelegramBotToken())
	if !ok {
		return nil, errors.New("invalid main Bot token")
	}
	q, err := originalQueue(cfg, db, id, g, api)
	if err != nil {
		return nil, err
	}
	if cfg.MainWebhookTransport() {
		return q, nil
	}
	check := func(c context.Context) error {
		info, e := originalReceiverInfo(c, api, cfg.TelegramBotToken())
		if e != nil {
			return e
		}
		if info.URL != "" {
			return errors.New("main Bot webhook is still active; drain it and deleteWebhook without dropping pending updates before restarting MTProto reception")
		}
		return nil
	}
	return q, q.ActivateNative(ctx, check)
}

func originalReceiverInfo(ctx context.Context, api *tg.DirectBotAPI, token string) (originalwebhook.RemoteReceiver, error) {
	var info struct {
		URL     *string `json:"url"`
		Pending *int64  `json:"pending_update_count"`
	}
	call, done := context.WithTimeout(ctx, 10*time.Second)
	defer done()
	if err := api.CallMethod(call, token, "getWebhookInfo", nil, &info); err != nil ||
		info.URL == nil || info.Pending == nil || *info.Pending < 0 {
		return originalwebhook.RemoteReceiver{}, errors.New("could not verify original main Bot transport with Telegram")
	}
	return originalwebhook.RemoteReceiver{URL: *info.URL, Pending: *info.Pending}, nil
}
func originalDelivery(bot *mtproto.Client, disp *mtproto.Dispatcher, api *tg.DirectBotAPI, token string) originalwebhook.Deliver {
	return func(ctx context.Context, e mtproto.WebhookEvent) error {
		// Bot API media descriptors carry no MTProto access hash. Recover the exact
		// attachment only if the original RPC session can still see this version.
		if m := e.Message; m != nil && m.Media != nil {
			call, done := context.WithTimeout(ctx, 12*time.Second)
			msgs, err := bot.GetMessages(call, m.ChatID, []int{m.ID})
			done()
			if err == nil && len(msgs) == 1 && msgs[0] != nil {
				v := msgs[0]
				same := m.EditDate == nil && v.EditDate == nil || m.EditDate != nil && v.EditDate != nil && m.EditDate.Equal(*v.EditDate)
				if same && v.ID == m.ID && v.ChatID == m.ChatID && v.Date.Equal(m.Date) && v.Media != nil && v.Media.Kind == m.Media.Kind {
					m.Media = v.Media
					m.Raw = v.Raw
				}
			}
		}
		return disp.DispatchWebhook(ctx, e, func(c context.Context, id, text string, alert bool) error {
			var ok bool
			err := api.CallMethod(c, token, "answerCallbackQuery", map[string]any{"callback_query_id": id, "text": text, "show_alert": alert}, &ok)
			if err == nil && !ok {
				return errors.New("Telegram declined callback acknowledgment")
			}
			return err
		})
	}
}
