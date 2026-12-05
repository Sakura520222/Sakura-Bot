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
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/redis/go-redis/v9"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/publishing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type Runtime struct {
	standaloneMain                    bool
	inPlaceMain                       bool
	original                          *originalwebhook.Queue
	flows                             *automation.Store
	redisClient                       *redis.Client
	assistantEngine                   AssistantEngine
	assistantIndexSearch              AssistantIndexSearch
	assistantIndexGate                AssistantIndexGate
	assistantPublicSearch             AssistantPublicSearch
	assistantPublicAIPlanner          AssistantPublicAIPlanner
	assistantPublicAISearch           AssistantPublicAISearch
	smartRewrite                      distribution.Rewrite
	targetReader                      channelMessageReader
	richPublisher                     nativeRichPublisher
	originalMedia                     originalMediaPrepare
	forwardingMedia                   *mediaassets.Store
	pollingAssistant                  bool
	qaWebhookKeys                     *crypto.KeyRing
	qaLegacy                          LegacyQADispatch
	qaConsumer                        string
	agents                            agentApprovalService
	distribution                      *distribution.Store
	publications                      *publishing.Store
	guard                             *managedguard.Store
	appealLegacyDefault               bool
	customOwner                       string
	customGeneration                  int64
	customAppealReady                 bool
	stars                             *billing.PaymentRouter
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
	mainInbox                         *mainInboxSlots
	identityMu                        sync.Mutex
	botUsername                       string
	identityUntil                     time.Time
}

func (r *Runtime) UseOriginalQueue(q *originalwebhook.Queue) { r.original = q }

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
	if e := cfg.ValidateMainTransport(); e != nil {
		return nil, e
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Env.Get("SAKURA_MAIN_TRANSPORT")), "mtproto") {
		return nil, nil
	}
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
	if logger == nil {
		logger = slog.Default()
	}
	repo := tenantstore.NewRepository(db)
	admission := billing.NewService(db, dialect)
	admitRule := admission.AdmitForwardingRule
	if cfg.InPlaceSaaS() {
		admitRule = admission.AdmitInPlaceForwardingRule
	}
	r := &Runtime{standaloneMain: account == "main" && cfg.IsSaaSMode() && dialect == database.DialectMySQL, inPlaceMain: cfg.InPlaceSaaS(), account: account, token: token, botID: botID, secret: secret, publicURL: endpoint, db: db, dialect: dialect,
		distribution: distribution.New(db, dialect, admitRule),
		guard:        managedguard.New(db.Scoped(), dialect), appealLegacyDefault: cfg.InPlaceSaaS(),
		archive: knowledgearchive.NewStore(db.Scoped(), dialect), repo: repo, onboarding: tenantstore.NewOnboardingService(repo),
		api: api.ForAccount(opmetrics.Main), logger: logger, now: time.Now, wake: make(chan struct{}, 1)}
	if cfg.InPlaceSaaS() {
		r.distribution.AllowOriginalAdmin()
	}
	if dialect == database.DialectMySQL {
		r.publications = publishing.New(db)
	}
	r.mainInbox = &mainInboxSlots{active: make(map[string]int)}
	if secret != "" {
		r.Handler = botapi.NewWebhookHandler(func(_ context.Context, id string) (string, bool, error) { return secret, id == r.account, nil }, r.enqueue)
	}
	r.distribution.UseFooterBotUsername(cfg.QABotUsername)
	return r, nil
}

type message struct {
	appealMedia
	nativeAppealMedia managedguard.AppealAttachment
	SuccessfulPayment *billing.StarsReceipt `json:"successful_payment"`
	RefundedPayment   *billing.StarsReceipt `json:"refunded_payment"`
	NewMembers        []signalUser          `json:"new_chat_members"`
	Protected         bool                  `json:"has_protected_content"`
	Thread            int                   `json:"message_thread_id"`
	ReplyTo           *struct {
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
	MyChatMember  *memberTransition         `json:"my_chat_member"`
	PreCheckout   *billing.StarsPreCheckout `json:"pre_checkout_query"`
	pin           *originalwebhook.Pin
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
	AppealID       string                       `json:"appeal_id,omitempty"`
	AppealEvidence *managedguard.AppealEvidence `json:"appeal_evidence,omitempty"`
	AppealMemberID int64                        `json:"appeal_member_id,omitempty"`
	QAUpdate       *crypto.Envelope             `json:"qa_update,omitempty"`
	Members        []int64                      `json:"members,omitempty"`
	Occurred       int64                        `json:"occurred,omitempty"`
	CommandID      int64                        `json:"command_id,omitempty"`
	Command        string                       `json:"command,omitempty"`
	Alias          string                       `json:"alias,omitempty"`
	GrantVersion   string                       `json:"grant_version,omitempty"`
	Question       string                       `json:"question,omitempty"`
	PublicAIActor  string                       `json:"public_ai_actor,omitempty"`
	Destination    int64                        `json:"destination,omitempty"`
	Topic          int                          `json:"topic,omitempty"`
	AgentRef       string                       `json:"agent_ref,omitempty"`
	AgentActor     string                       `json:"agent_actor,omitempty"`
	AgentChoice    string                       `json:"agent_choice,omitempty"`
	CallbackID     string                       `json:"callback_id,omitempty"`
	GuardCase      string                       `json:"guard_case,omitempty"`
	MessageID      int64                        `json:"message_id,omitempty"`
	User           int64                        `json:"user,omitempty"`
	ChatID         int64                        `json:"chat_id,omitempty"`
	RequestID      int32                        `json:"request_id,omitempty"`
	Picker         *tenantstore.BindPicker      `json:"picker,omitempty"`
	Community      string                       `json:"community,omitempty"`
	Asset          string                       `json:"asset,omitempty"`
	Source         *knowledgearchive.Mutation   `json:"source,omitempty"`
}

func (r *Runtime) route(ctx context.Context, u update) (string, string, task, error) {
	if u.MyChatMember != nil {
		return r.mainIndexMembership(ctx, u)
	}
	if r.account == "assistant" {
		return r.routeAssistant(ctx, u.Message)
	}
	banTenant, ban, err := r.routeWebhookAppealBanChange(ctx, u.ChatMember)
	if err != nil {
		return "", "", task{}, err
	}
	if r.flows != nil && r.customOwner == "" {
		if matched, kind, tid, t, e := r.routeSignal(ctx, u, nil); matched {
			if kind != "" || e != nil || banTenant == "" {
				if kind == "workflow_join" && tid == banTenant && t.Asset == ban.Asset {
					t.AppealMemberID = ban.User
				}
				return kind, tid, t, e
			}
		}
	}
	if banTenant != "" {
		return appealBanChange, banTenant, ban, nil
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
	if !chat.Enabled || chat.ChatType != tenant.ChatTypeChannel || u.pin != nil && (u.pin.Chat != m.Chat.ID || u.pin.Tenant != chat.TenantID || u.pin.Asset != chat.ID || u.pin.Community != chat.CommunityID) {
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
	if r.original == nil && r.standaloneMain {
		var mode string
		e := r.db.Raw().QueryRowContext(ctx, "SELECT mode FROM main_bot_transport WHERE bot_id=?", r.botID).Scan(&mode)
		if e == nil {
			return errors.New("original receiver already owns this Bot")
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
	}
	return r.acceptUpdate(ctx, account, updateID, raw)
}
func (r *Runtime) withStandaloneMain(ctx context.Context, operation func(context.Context) error) error {
	tx, e := r.db.Raw().BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var mode string
	e = tx.QueryRowContext(ctx, "SELECT mode FROM main_bot_transport WHERE bot_id=? FOR SHARE", r.botID).Scan(&mode)
	if e == nil {
		return errors.New("main Bot has an original receiver; align SAKURA_MAIN_TRANSPORT on all hosted roles")
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if e = operation(ctx); e != nil {
		return e
	}
	return tx.Commit()
}
func (r *Runtime) acceptUpdate(ctx context.Context, account string, updateID int64, raw json.RawMessage) error {
	if account != r.account || updateID <= 0 {
		return errors.New("incorrect bot account or update ID")
	}
	var u update
	if err := json.Unmarshal(raw, &u); err != nil {
		return botapi.ErrInvalidUpdate
	}
	u.raw = raw
	if handled, err := r.acceptStars(ctx, account, updateID, u); handled {
		return err
	}
	managedMessage := u.Message
	if managedMessage == nil && u.EditedMessage != nil {
		edited := *u.EditedMessage
		edited.EditDate = max(edited.EditDate, 1)
		managedMessage = &edited
	}
	claimed, kind, tenantID, job, err := r.routeManagedAppeal(ctx, managedMessage)
	if err != nil {
		return err
	}
	var pin originalwebhook.Pin
	if r.original != nil {
		original := raw
		if claimed {
			// Keep the cutover's authenticated delivery receipt without
			// copying managed applicant evidence into the old receiver.
			original = json.RawMessage(`{}`)
		}
		var e error
		pin, e = r.original.Capture(ctx, updateID, original)
		if e != nil {
			return e
		}
		u.pin = &pin
	}
	var present int
	err = r.db.Raw().QueryRowContext(ctx, `SELECT 1 FROM telegram_webhook_inbox WHERE account_id=? AND bot_id=? AND update_id=?`, account, r.botID, updateID).Scan(&present)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if pin.RejectHosted {
		return r.enqueueTask(ctx, account, updateID, "", "", task{})
	}
	if !claimed {
		kind, tenantID, job, err = r.route(ctx, u)
		if err != nil {
			return err
		}
	}
	if r.original != nil && pin.Chat < 0 && kind != "" && (pin.Tenant != tenantID || pin.Asset == "" || job.Asset != pin.Asset || job.Community != pin.Community || pin.OldGuard && (kind == "guard" || kind == "guard_review" || kind == "guard_report")) {
		kind, tenantID, job = "", "", task{}
	}
	return r.enqueueTask(ctx, account, updateID, kind, tenantID, job)
}

func (r *Runtime) enqueueTask(ctx context.Context, account string, updateID int64, kind, tenantID string, job task) error {
	state := "pending"
	payload := ""
	if kind == "index_membership" {
		state = "done" // The enrollment and membership watermark already committed.
	} else if kind == "" {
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
	if kind == "qa_legacy" {
		partition = "qa:" + strconv.FormatInt(job.ChatID, 10)
	} else if kind == "archive" || kind == "guard" || kind == "workflow_join" || kind == "guard_report" || kind == appealBanChange {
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
	args := []any{account, r.botID, updateID, tenantID, partition, kind, payload, state, now, now}
	hostedMain := kind != "" && r.mainInboxTransport() != ""
	if tenantID != "" || r.qaWebhookKeys != nil || hostedMain {
		stored, err := r.withReceiptWrite(ctx, tenantID, hostedMain, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, query, args...)
			return err
		})
		if err != nil || !stored {
			return err
		}
	} else if _, e := r.db.Raw().ExecContext(ctx, query, args...); e != nil {
		return e
	}
	if kind != "" {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

func (r *Runtime) lockActiveInboxTenant(ctx context.Context, tx *sql.Tx, tenantID string, exclusive bool) (bool, error) {
	query := "SELECT id FROM tenants WHERE id=? AND status='active'"
	if r.dialect == database.DialectMySQL {
		if exclusive {
			query += " FOR UPDATE"
		} else {
			query += " FOR SHARE"
		}
	}
	var id string
	err := tx.QueryRowContext(ctx, query, tenantID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (r *Runtime) mainInboxTransport() string {
	if r.dialect != database.DialectMySQL {
		return ""
	}
	switch {
	case r.account == "main" && (r.inPlaceMain || r.original != nil):
		return "webhook"
	case r.account == "main-native" && r.inPlaceMain:
		return "mtproto"
	default:
		return ""
	}
}

func (r *Runtime) lockMainInboxTransport(ctx context.Context, tx *sql.Tx) error {
	if mode := r.mainInboxTransport(); mode != "" {
		return originalwebhook.RequireMainInboxTransport(ctx, tx, r.botID, mode)
	}
	return nil
}

// withReceiptWrite holds the tenant lifecycle fence until the receipt has
// committed. QA transport checks retain their existing lock order.
func (r *Runtime) withReceiptWrite(ctx context.Context, tenantID string, hostedMain bool, write func(*sql.Tx) error) (bool, error) {
	tx, err := r.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if hostedMain {
		if err := r.lockMainInboxTransport(ctx, tx); err != nil {
			return false, err
		}
	}
	if r.qaWebhookKeys != nil {
		if err := r.lockQAReceiver(ctx, tx); err != nil {
			return false, err
		}
	}
	if tenantID != "" {
		active, err := r.lockActiveInboxTenant(ctx, tx, tenantID, false)
		if err != nil || !active {
			return false, err
		}
	}
	if err := write(tx); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (r *Runtime) register(ctx context.Context) error {
	if r.publicURL == "" {
		return nil
	}
	var ok bool
	allowed := []string{"message", "edited_message", "channel_post", "edited_channel_post"}
	if r.flows != nil || r.guard != nil {
		allowed = append(allowed, "chat_member")
	}
	if r.account == "main" && r.customOwner == "" {
		allowed = append(allowed, "my_chat_member")
	}
	if r.agents != nil {
		allowed = append(allowed, "callback_query")
	}
	if r.customOwner != "" || r.account == "assistant" {
		allowed = []string{"message"}
	}
	if r.original != nil {
		allowed = []string{"message", "edited_message", "channel_post", "edited_channel_post", "callback_query", "chat_member", "my_chat_member", "chat_join_request"}
	}
	if r.stars != nil {
		allowed = append(allowed, "pre_checkout_query")
	}
	send := func(ctx context.Context) error {
		err := r.api.CallMethod(ctx, r.token, "setWebhook", map[string]any{"url": r.publicURL, "secret_token": r.secret,
			"allowed_updates": allowed, "drop_pending_updates": false}, &ok)
		if err != nil || !ok {
			return errors.New("Telegram rejected webhook registration or did not respond")
		}
		return nil
	}
	if r.original != nil {
		return r.original.Register(ctx, send)
	}
	if r.standaloneMain {
		return r.withStandaloneMain(ctx, send)
	}
	return send(ctx)
}
