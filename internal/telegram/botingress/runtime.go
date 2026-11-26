// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package botingress routes signed Bot API updates to a durable, account-scoped inbox.
package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/redis/go-redis/v9"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type Runtime struct {
	flows                             *automation.Store
	redisClient                       *redis.Client
	assistantEngine                   AssistantEngine
	smartRewrite                      distribution.Rewrite
	pollingAssistant                  bool
	agents                            agentApprovalService
	distribution                      *distribution.Store
	guard                             *managedguard.Store
	customOwner                       string
	customGeneration                  int64
	Handler                           *botapi.WebhookHandler
	account, token, secret, publicURL string
	botID                             int64
	db                                *database.PlatformDB
	dialect                           database.Dialect
	archive                           *knowledgearchive.Store
	repo                              *tenantstore.Repository
	onboarding                        *tenantstore.OnboardingService
	api                               *tg.DirectBotAPI
	logger                            *slog.Logger
	now                               func() time.Time
	wake                              chan struct{}
	identityMu                        sync.Mutex
	botUsername                       string
	identityUntil                     time.Time
}

func (r *Runtime) Identity(ctx context.Context) (int64, string) {
	r.identityMu.Lock()
	defer r.identityMu.Unlock()
	if !r.now().Before(r.identityUntil) {
		me, err := r.api.GetMe(ctx, r.token)
		if err != nil || me == nil || me.ID != r.botID || !me.IsBot || me.Username == "" {
			r.botUsername = ""
			r.identityUntil = r.now().Add(3 * time.Second)
			return 0, ""
		}
		r.botUsername = me.Username
		r.identityUntil = r.now().Add(10 * time.Minute)
	}
	if r.botUsername == "" {
		return 0, ""
	}
	return r.botID, r.botUsername
}

var secretPattern = regexp.MustCompile("^[A-Za-z0-9_-]{1,256}$")

// UseArchive selects the store which participates in the control plane's transactional event publication.
func (r *Runtime) UseArchive(archive *knowledgearchive.Store) { r.archive = archive }

func NewMain(cfg *config.Config, db *database.PlatformDB, dialect database.Dialect, api *tg.DirectBotAPI, logger *slog.Logger) (*Runtime, error) {
	secret := cfg.TelegramWebhookSecret()
	endpoint := strings.TrimSpace(cfg.Env.Get("TELEGRAM_WEBHOOK_PUBLIC_URL"))
	if secret == "" && endpoint == "" {
		return nil, nil
	}
	if !secretPattern.MatchString(secret) {
		return nil, errors.New("invalid TELEGRAM_WEBHOOK_SECRET")
	}
	if endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.EscapedPath() != "/webhooks/telegram/bot/main" {
			return nil, errors.New("TELEGRAM_WEBHOOK_PUBLIC_URL must be an HTTPS URL ending in /webhooks/telegram/bot/main")
		}
	}
	return mainRuntime(cfg, db, dialect, api, logger, "main", secret, endpoint)
}

// NewNativeMain consumes only the updates from the existing MTProto dispatcher.
func NewNativeMain(cfg *config.Config, db *database.PlatformDB, dialect database.Dialect, api *tg.DirectBotAPI, logger *slog.Logger) (*Runtime, error) {
	return mainRuntime(cfg, db, dialect, api, logger, "main-native", "", "")
}

func mainRuntime(cfg *config.Config, db *database.PlatformDB, dialect database.Dialect, api *tg.DirectBotAPI, logger *slog.Logger, account, secret, endpoint string) (*Runtime, error) {
	token := cfg.TelegramBotToken()
	botID, ok := tg.BotIDFromToken(token)
	if !ok {
		return nil, errors.New("a valid main bot token is required for webhook ingress")
	}
	if api == nil {
		api = tg.NewDirectBotAPI()
	}
	if logger == nil {
		logger = slog.Default()
	}
	repo := tenantstore.NewRepository(db)
	r := &Runtime{account: account, token: token, botID: botID, secret: secret, publicURL: endpoint, db: db, dialect: dialect,
		distribution: distribution.New(db, dialect, billing.NewService(db, dialect).AdmitForwardingRule),
		guard:        managedguard.New(db.Scoped(), dialect),
		archive:      knowledgearchive.NewStore(db.Scoped(), dialect), repo: repo, onboarding: tenantstore.NewOnboardingService(repo),
		api: api, logger: logger, now: time.Now, wake: make(chan struct{}, 1)}
	if secret != "" {
		r.Handler = botapi.NewWebhookHandler(func(_ context.Context, id string) (string, bool, error) { return secret, id == r.account, nil }, r.enqueue)
	}
	return r, nil
}

type message struct {
	NewMembers []signalUser `json:"new_chat_members"`
	Protected  bool         `json:"has_protected_content"`
	Thread     int          `json:"message_thread_id"`
	ReplyTo    *struct {
		ID   int64 `json:"message_id"`
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
	} `json:"reply_to_message"`
	Entities        []messageEntity `json:"entities"`
	CaptionEntities []messageEntity `json:"caption_entities"`
	ID              int64           `json:"message_id"`
	Date            int64           `json:"date"`
	EditDate        int64           `json:"edit_date"`
	Chat            struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
	From *struct {
		ID  int64 `json:"id"`
		Bot bool  `json:"is_bot"`
	} `json:"from"`
	ViaBot     *struct{} `json:"via_bot"`
	Forward    *struct{} `json:"forward_origin"`
	SenderChat *struct{} `json:"sender_chat"`
	GuestUser  *struct{} `json:"guest_bot_caller_user"`
	GuestChat  *struct{} `json:"guest_bot_caller_chat"`
	BusinessID string    `json:"business_connection_id"`
	Text       string    `json:"text"`
	Caption    string    `json:"caption"`
	Shared     *struct {
		RequestID int32 `json:"request_id"`
		ChatID    int64 `json:"chat_id"`
	} `json:"chat_shared"`
}

type update struct {
	ChatMember    *memberTransition `json:"chat_member"`
	Callback      *agentCallback    `json:"callback_query"`
	raw           json.RawMessage
	ID            int64    `json:"update_id"`
	EditedMessage *message `json:"edited_message"`
	Message       *message `json:"message"`
	Post          *message `json:"channel_post"`
	Edit          *message `json:"edited_channel_post"`
}

// Only the fields used by the consumer enter storage. In particular, neither a
// raw start token nor a full Telegram profile is retained.
type task struct {
	Members      []int64                    `json:"members,omitempty"`
	Occurred     int64                      `json:"occurred,omitempty"`
	CommandID    int64                      `json:"command_id,omitempty"`
	Command      string                     `json:"command,omitempty"`
	Alias        string                     `json:"alias,omitempty"`
	GrantVersion string                     `json:"grant_version,omitempty"`
	Question     string                     `json:"question,omitempty"`
	Destination  int64                      `json:"destination,omitempty"`
	Topic        int                        `json:"topic,omitempty"`
	AgentRef     string                     `json:"agent_ref,omitempty"`
	AgentActor   string                     `json:"agent_actor,omitempty"`
	AgentChoice  string                     `json:"agent_choice,omitempty"`
	CallbackID   string                     `json:"callback_id,omitempty"`
	GuardCase    string                     `json:"guard_case,omitempty"`
	MessageID    int64                      `json:"message_id,omitempty"`
	User         int64                      `json:"user,omitempty"`
	ChatID       int64                      `json:"chat_id,omitempty"`
	RequestID    int32                      `json:"request_id,omitempty"`
	Picker       *tenantstore.BindPicker    `json:"picker,omitempty"`
	Community    string                     `json:"community,omitempty"`
	Asset        string                     `json:"asset,omitempty"`
	Source       *knowledgearchive.Mutation `json:"source,omitempty"`
}

func (r *Runtime) route(ctx context.Context, u update) (string, string, task, error) {
	if r.account == "assistant" {
		return r.routeAssistant(ctx, u.Message)
	}
	if r.flows != nil && r.customOwner == "" {
		if matched, kind, tid, t, e := r.routeSignal(ctx, u, nil); matched {
			return kind, tid, t, e
		}
	}
	if r.agents != nil && r.customOwner == "" {
		if matched, kind, tid, job, err := r.routeAgent(ctx, u); matched {
			return kind, tid, job, err
		}
	}
	if r.customOwner == "" && r.guard != nil {
		m := u.Message
		if u.EditedMessage != nil {
			m = u.EditedMessage
		}
		if m != nil && (m.Chat.Type == "group" || m.Chat.Type == "supergroup") {
			return r.routeGuard(ctx, u.ID, m, u.EditedMessage != nil)
		}
	}
	if r.customOwner != "" {
		if u.Message == nil || u.Message.Chat.Type != "private" {
			return "", "", task{}, nil
		}
		ctx = tenant.WithContext(ctx, tenant.Context{TenantID: r.customOwner})
	}
	if m := u.Message; m != nil {
		if m.Chat.Type != "private" || m.From == nil || m.From.Bot || m.Chat.ID <= 0 || m.From.ID != m.Chat.ID || m.ViaBot != nil || m.Forward != nil || m.SenderChat != nil || m.GuestUser != nil || m.GuestChat != nil || m.BusinessID != "" {
			return "", "", task{}, nil
		}
		if m.Shared != nil {
			if m.Shared.RequestID == 0 || m.Shared.RequestID == -1<<31 || m.Shared.ChatID >= 0 {
				return "", "", task{}, nil
			}
			tid, err := r.onboarding.SelectionTenant(ctx, r.botID, m.From.ID, m.Shared.RequestID)
			if err != nil || tid == "" {
				return "", "", task{}, err
			}
			return "selection", tid, task{User: m.From.ID, RequestID: m.Shared.RequestID, ChatID: m.Shared.ChatID}, nil
		}
		args := strings.Fields(m.Text)
		if len(args) != 2 || args[0] != "/start" || !strings.HasPrefix(args[1], tenantstore.BindTokenPrefix) {
			return "", "", task{}, nil
		}
		picker, err := r.onboarding.OpenPicker(ctx, r.botID, m.From.ID, args[1])
		if errors.Is(err, tenantstore.ErrInvalidBindChallenge) {
			return "", "", task{}, nil
		}
		if err != nil {
			return "", "", task{}, err
		}
		picker.CustomBot = r.customOwner != ""
		return "picker", picker.TenantID, task{User: m.From.ID, Picker: &picker}, nil
	}
	m := u.Post
	if u.Edit != nil {
		m = u.Edit
	}
	if m == nil || m.Chat.Type != "channel" || m.Chat.ID >= 0 || m.ID <= 0 || m.Date <= 0 || m.BusinessID != "" {
		return "", "", task{}, nil
	}
	chat, err := r.repo.ResolveChatOwner(ctx, m.Chat.ID)
	if errors.Is(err, tenantstore.ErrNotFound) {
		return "", "", task{}, nil
	}
	if err != nil {
		return "", "", task{}, err
	}
	if !chat.Enabled || chat.ChatType != tenant.ChatTypeChannel {
		return "", "", task{}, nil
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: chat.TenantID, CommunityID: chat.CommunityID})
	if m.Protected {
		if err := r.archive.BlockTelegramEvidence(ctx, *chat, m.ID); err != nil {
			return "", "", task{}, err
		}
	}
	if r.distribution != nil {
		if canonical, ok := distribution.DecodeUpdate(u.raw); ok {
			if err := r.distribution.Observe(ctx, *chat, r.botID, u.ID, canonical, false); err != nil {
				return "", "", task{}, err
			}
		}
	}
	text := m.Text
	if text == "" {
		text = m.Caption
	}
	if strings.TrimSpace(text) == "" {
		if u.Edit == nil {
			return "", "", task{}, nil
		}
		text = ""
	}
	if len(text) > vectorstore.MaxTextBytes {
		return "", "", task{}, nil
	}
	changed := m.Date
	if u.Edit != nil {
		if m.EditDate < m.Date {
			return "", "", task{}, nil
		}
		changed = m.EditDate
	}
	src := knowledgearchive.Mutation{MessageID: m.ID, PublishedAt: m.Date, ChangedAt: changed, Text: text, ProtectionKnown: true, Protected: m.Protected}
	accept, err := r.archive.AcceptWebhookSource(ctx, *chat, src)
	if !accept || err != nil {
		return "", "", task{}, err
	}
	return "archive", chat.TenantID, task{ChatID: m.Chat.ID, Community: chat.CommunityID, Asset: chat.ID, Source: &src}, nil
}

func (r *Runtime) enqueue(ctx context.Context, account string, updateID int64, raw json.RawMessage) error {
	if account != r.account || updateID <= 0 {
		return errors.New("incorrect bot account or update ID")
	}
	var u update
	if err := json.Unmarshal(raw, &u); err != nil {
		return botapi.ErrInvalidUpdate
	}
	u.raw = raw
	var present int
	err := r.db.Raw().QueryRowContext(ctx, `SELECT 1 FROM telegram_webhook_inbox WHERE account_id=? AND bot_id=? AND update_id=?`, account, r.botID, updateID).Scan(&present)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	kind, tenantID, job, err := r.route(ctx, u)
	if err != nil {
		return err
	}
	return r.enqueueTask(ctx, account, updateID, kind, tenantID, job)
}

func (r *Runtime) enqueueTask(ctx context.Context, account string, updateID int64, kind, tenantID string, job task) error {
	state := "pending"
	payload := ""
	if kind == "" {
		// Persist only a receipt for ignored deliveries. A retry after a chat
		// changes owners cannot be routed into its new tenant.
		state = "ignored"
	} else {
		data, err := json.Marshal(job)
		if err != nil {
			return err
		}
		payload = string(data)
	}
	partition := ""
	if kind == "archive" || kind == "guard" || kind == "workflow_join" || kind == "guard_report" {
		partition = "asset:" + job.Asset
	} else if kind != "" {
		partition = "user:" + strconv.FormatInt(job.User, 10)
	}
	query := `INSERT INTO telegram_webhook_inbox (account_id,bot_id,update_id,tenant_id,partition_key,kind,payload,status,available_at,created_at)
      VALUES (?,?,?,?,?,?,?,?,?,?)`
	if r.dialect == database.DialectMySQL {
		query += " ON DUPLICATE KEY UPDATE update_id=update_id"
	} else {
		query += " ON CONFLICT(account_id,bot_id,update_id) DO NOTHING"
	}
	now := r.now().UnixMilli()
	if kind == "assistant" {
		return r.enqueueAsk(ctx, updateID, tenantID, query, job, payload)
	}
	if _, err := r.db.Raw().ExecContext(ctx, query, account, r.botID, updateID, tenantID, partition, kind, payload, state, now, now); err != nil {
		return err
	}
	if kind != "" {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

func (r *Runtime) register(ctx context.Context) error {
	if r.publicURL == "" {
		return nil
	}
	var ok bool
	allowed := []string{"message", "edited_message", "channel_post", "edited_channel_post"}
	if r.flows != nil {
		allowed = append(allowed, "chat_member")
	}
	if r.agents != nil {
		allowed = append(allowed, "callback_query")
	}
	if r.customOwner != "" || r.account == "assistant" {
		allowed = []string{"message"}
	}
	err := r.api.CallMethod(ctx, r.token, "setWebhook", map[string]any{"url": r.publicURL, "secret_token": r.secret,
		"allowed_updates": allowed, "drop_pending_updates": false}, &ok)
	if err != nil || !ok {
		return errors.New("Telegram rejected webhook registration or did not respond")
	}
	return nil
}
