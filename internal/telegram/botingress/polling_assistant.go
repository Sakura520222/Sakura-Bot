package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

// NewPollingAssistant shares the existing QA identity. The main console can use
// this handle to manage grants; only sakura-qa runs the inbox consumer.
func NewPollingAssistant(cfg *config.Config, pdb *database.PlatformDB, d database.Dialect, api *tg.DirectBotAPI, logger *slog.Logger) (*Runtime, error) {
	if cfg.QAUsesWebhook() || cfg.MultiReplicaEnabled() {
		return nil, errors.New("in-place QA polling requires a single polling receiver")
	}
	return sharedQAAccount(cfg, pdb, d, api, logger)
}
func sharedQAAccount(cfg *config.Config, pdb *database.PlatformDB, d database.Dialect, api *tg.DirectBotAPI, logger *slog.Logger) (*Runtime, error) {
	token := cfg.QABotToken()
	id, valid := tg.BotIDFromToken(token)
	main, ok := tg.BotIDFromToken(cfg.TelegramBotToken())
	if !ok || !valid || id == main {
		return nil, errors.New("in-place polling requires distinct existing main and QA Bot identities")
	}
	var taken int
	//nolint:tenantsql // Refuse any tenant Custom Bot using the deployment's QA identity.
	err := pdb.Raw().QueryRow(`SELECT COUNT(*) FROM tenant_custom_bots WHERE bot_id=?`, id).Scan(&taken)
	if err != nil {
		return nil, err
	}
	if taken != 0 {
		return nil, errors.New("QA polling identity belongs to a tenant Custom Bot")
	}
	r := assistantRuntime(pdb, d, api, logger, token, id)
	r.pollingAssistant = true
	r.guard = managedguard.New(pdb.Scoped(), d)
	return r, nil
}
func (r *Runtime) RunPollingAssistant(ctx context.Context) error {
	if !r.pollingAssistant || r.Handler != nil {
		return errors.New("not a polling assistant inbox")
	}
	return r.consumeInbox(ctx, false)
}

type pollingPeer struct {
	ID int64 `json:"id"`
}
type pollingOrigin struct {
	Chat    pollingPeer `json:"chat"`
	From    pollingPeer `json:"from"`
	User    pollingPeer `json:"user"`
	Message *struct {
		Chat pollingPeer `json:"chat"`
	} `json:"message"`
}

func pollingSource(raw json.RawMessage) (int64, int64, error) {
	// Only Telegram's outer update and its own callback message determine the
	// execution chat. Forwarded, quoted, and replied-to chats are not ownership.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return 0, 0, err
	}
	var chat, actor int64
	for kind, value := range fields {
		if kind == "update_id" {
			continue
		}
		var v pollingOrigin
		if err := json.Unmarshal(value, &v); err != nil {
			return 0, 0, err
		}
		if kind == "callback_query" && v.Message != nil {
			v.Chat = v.Message.Chat
		}
		who := v.From.ID
		if who == 0 {
			who = v.User.ID
		}
		if chat != 0 && v.Chat.ID != 0 && chat != v.Chat.ID || actor != 0 && who != 0 && actor != who {
			return 0, 0, botapi.ErrInvalidUpdate
		}
		if v.Chat.ID != 0 {
			chat = v.Chat.ID
		}
		if who != 0 {
			actor = who
		}
	}
	return chat, actor, nil
}
func (r *Runtime) privateLegacyAllowed(ctx context.Context, actor int64) (bool, error) {
	if actor <= 0 {
		return false, nil
	}
	var linked, defaultMember bool
	err := r.db.Raw().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM user_identities WHERE provider='telegram_oidc' AND subject=?),
		EXISTS(SELECT 1 FROM user_identities i JOIN platform_users u ON u.id=i.user_id AND u.status='active'
		JOIN tenant_members m ON m.user_id=i.user_id AND m.tenant_id=? AND m.status='active'
		JOIN tenants t ON t.id=m.tenant_id AND t.status='active' WHERE i.provider='telegram_oidc' AND i.subject=?)`,
		strconv.FormatInt(actor, 10), tenant.DefaultTenantID, strconv.FormatInt(actor, 10)).Scan(&linked, &defaultMember)
	return !linked || defaultMember, err
}
func pollingCommand(m *message) (string, int64) {
	if m == nil {
		return "", 0
	}
	word, tail := commandWord(m.Text)
	name, _, _ := strings.Cut(word, "@")
	if name == "/"+assistantPublicSearchCommand || name == "/"+assistantPublicAICommand {
		return name, 0
	}
	if name != "/ask" && name != "/search" && name != "/summary" && name != "/help" && name != "/guard_review" {
		return "", 0
	}
	if m.Chat.Type == "private" {
		target, _ := commandWord(tail)
		if gid, err := strconv.ParseInt(target, 10, 64); err == nil && gid < 0 {
			return name, gid
		}
	}
	return name, 0
}

// RoutePollingAssistant returns false only when the original QA dispatcher may
// receive this update. A database failure never hands an unknown scope to legacy QA.
func (r *Runtime) RoutePollingAssistant(ctx context.Context, raw json.RawMessage) (bool, error) {
	if !r.pollingAssistant {
		return true, errors.New("not a polling assistant")
	}
	var u update
	if err := json.Unmarshal(raw, &u); err != nil || u.ID <= 0 {
		return true, botapi.ErrInvalidUpdate
	}
	var receipt int
	err := r.db.Raw().QueryRowContext(ctx, `SELECT 1 FROM telegram_webhook_inbox WHERE account_id=? AND bot_id=? AND update_id=?`, r.account, r.botID, u.ID).Scan(&receipt)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return true, err
	}
	return r.routeSharedQA(ctx, raw, u, func(kind, tid string, job task) error { return r.enqueueTask(ctx, r.account, u.ID, kind, tid, job) })
}

// The webhook consumer uses the same eligibility checks immediately before
// a legacy dispatch. It must never transfer an old update to a different owner.
func (r *Runtime) routeSharedQA(ctx context.Context, raw json.RawMessage, u update, record func(string, string, task) error) (bool, error) {
	chat, actor, err := pollingSource(raw)
	if err != nil {
		return true, botapi.ErrInvalidUpdate
	}
	cmd, dmTarget := pollingCommand(u.Message)
	if cmd == "/"+assistantPublicSearchCommand || cmd == "/"+assistantPublicAICommand {
		kind, tid, job, err := r.routeAssistant(ctx, u.Message)
		if err != nil {
			return true, err
		}
		return true, record(kind, tid, job)
	}
	target := chat
	if dmTarget != 0 {
		target = dmTarget
	}
	if target < 0 {
		owner, err := r.repo.ResolveChatOwner(ctx, target)
		if err != nil && !errors.Is(err, tenantstore.ErrNotFound) {
			return true, err
		}
		if owner != nil {
			if owner.Enabled && u.Message != nil && cmd != "" {
				var kind, tid string
				var job task
				if cmd == "/guard_review" {
					m := u.Message
					command := strings.TrimSpace(m.Text)
					name, _, _ := strings.Cut(command, "@")
					if m.Chat.ID < 0 && name == cmd && m.Forward == nil && m.ViaBot == nil && m.ReplyTo != nil && m.ReplyTo.ID > 0 && m.ReplyTo.Chat.ID == m.Chat.ID {
						kind, tid, job, err = r.routeGuard(ctx, u.ID, m, false)
					}
				} else {
					kind, tid, job, err = r.routeAssistant(ctx, u.Message)
				}
				if err != nil {
					return true, err
				}
				if kind != "" && (tid != owner.TenantID || job.Asset != owner.ID) {
					return true, record("", "", task{})
				}
				if kind != "" && tid == owner.TenantID && job.Asset == owner.ID &&
					(kind == "guard_review" || owner.TenantID != tenant.DefaultTenantID || job.Command != "help" || dmTarget != 0) {
					return true, record(kind, tid, job)
				}
			}
			if !owner.Enabled || owner.TenantID != tenant.DefaultTenantID || dmTarget != 0 {
				return true, record("", owner.TenantID, task{})
			}
			return false, nil
		}
		if dmTarget != 0 {
			return true, record("", "", task{})
		}
		// Unbound legacy groups retain their existing verification, subscription
		// and configured discussion-group admission checks inside the old dispatcher.
		if actor > 0 {
			allowed, err := r.privateLegacyAllowed(ctx, actor)
			if err != nil {
				return true, err
			}
			if !allowed {
				return true, record("", "", task{})
			}
		}
		return false, nil
	}
	if actor > 0 {
		allowed, err := r.privateLegacyAllowed(ctx, actor)
		if err != nil {
			return true, err
		}
		if !allowed {
			return true, record("", "", task{})
		}
	}
	return false, nil
}
