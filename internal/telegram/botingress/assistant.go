// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type AssistantEngine interface {
	AnswerTelegram(context.Context, AssistantGrant, string, string, string, func(context.Context) error, AssistantReplyCheckpoint) error
	CheckTelegramSource(context.Context, int64) error
}

type AssistantReplyCheckpoint func(context.Context, *database.TenantTx, string, string, []knowledgearchive.Source) error

const assistantAccountingRetry = 15 * time.Second

func (r *Runtime) UseAssistantEngine(e AssistantEngine) { r.assistantEngine = e }
func NewAssistant(cfg *config.Config, pdb *database.PlatformDB, d database.Dialect, api *tg.DirectBotAPI, logger *slog.Logger) (*Runtime, error) {
	token := strings.TrimSpace(cfg.Env.Get("HOSTED_ASSISTANT_BOT_TOKEN"))
	secret := strings.TrimSpace(cfg.Env.Get("ASSISTANT_WEBHOOK_SECRET"))
	endpoint := strings.TrimSpace(cfg.Env.Get("ASSISTANT_WEBHOOK_PUBLIC_URL"))
	if token == "" && secret == "" && endpoint == "" {
		return nil, nil
	}
	id, ok := tg.BotIDFromToken(token)
	if !ok || !secretPattern.MatchString(secret) {
		return nil, errors.New("hosted assistant requires a dedicated bot token and webhook secret")
	}
	if _, ok := tg.BotIDFromToken(cfg.TelegramBotToken()); !ok {
		return nil, errors.New("hosted assistant requires the main Bot for channel authorization")
	}
	for _, other := range []string{cfg.TelegramBotToken(), cfg.QABotToken()} {
		if otherID, ok := tg.BotIDFromToken(other); ok && id == otherID {
			return nil, errors.New("hosted assistant identity overlaps main or polling QA Bot")
		}
	}
	if secret == cfg.TelegramWebhookSecret() {
		return nil, errors.New("hosted assistant webhook secret must be independent")
	}
	check, stop := context.WithTimeout(context.Background(), 3*time.Second)
	var taken int
	//nolint:tenantsql // Platform bot identities must not overlap any tenant-managed bot.
	err := pdb.Raw().QueryRowContext(check, "SELECT COUNT(*) FROM tenant_custom_bots WHERE bot_id=?", id).Scan(&taken)
	stop()
	if err != nil {
		return nil, err
	}
	if taken > 0 {
		return nil, errors.New("assistant identity is already bound as a tenant Custom Bot")
	}
	if endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.EscapedPath() != "/webhooks/telegram/bot/assistant" {
			return nil, errors.New("invalid ASSISTANT_WEBHOOK_PUBLIC_URL")
		}
	}
	r := assistantRuntime(pdb, d, api, logger, token, id)
	r.secret, r.publicURL = secret, endpoint
	r.Handler = botapi.NewWebhookHandler(func(_ context.Context, a string) (string, bool, error) { return secret, a == "assistant", nil }, r.enqueue)
	return r, nil
}
func assistantRuntime(pdb *database.PlatformDB, d database.Dialect, api *tg.DirectBotAPI, logger *slog.Logger, token string, id int64) *Runtime {
	if logger == nil {
		logger = slog.Default()
	}
	return &Runtime{account: "assistant", token: token, botID: id, db: pdb, dialect: d, repo: tenantstore.NewRepository(pdb), archive: knowledgearchive.NewStore(pdb.Scoped(), d), api: api.ForAccount(opmetrics.Assistant), logger: logger, now: time.Now, wake: make(chan struct{}, 1)}
}
func commandWord(input string) (string, string) {
	input = strings.TrimSpace(input)
	i := strings.IndexFunc(input, unicode.IsSpace)
	if i < 0 {
		return input, ""
	}
	return input[:i], strings.TrimSpace(input[i:])
}
func (r *Runtime) routeAssistant(ctx context.Context, m *message) (string, string, task, error) {
	if m == nil || m.ID <= 0 || m.From == nil || m.From.ID <= 0 || m.From.Bot || m.SenderChat != nil || m.Forward != nil || m.ViaBot != nil || m.GuestUser != nil || m.GuestChat != nil || m.BusinessID != "" {
		return "", "", task{}, nil
	}
	text := strings.TrimSpace(m.Text)
	cmd, tail := commandWord(text)
	name, mention, mentioned := strings.Cut(cmd, "@")
	question := name == "/ask" || name == "/search"
	publicAI := name == "/"+assistantPublicAICommand
	if !question && !publicAI && name != "/summary" && name != "/help" && name != "/"+assistantPublicSearchCommand {
		return "", "", task{}, nil
	}
	if mentioned {
		_, username := r.Identity(ctx)
		if username == "" {
			return "", "", task{}, errors.New("assistant identity unavailable")
		}
		if !strings.EqualFold(username, mention) {
			return "", "", task{}, nil
		}
	}
	if name == "/"+assistantPublicSearchCommand {
		return r.routeAssistantPublicSearch(ctx, m, tail)
	}
	group := m.Chat.ID
	switch m.Chat.Type {
	case "private":
		if m.From.ID != m.Chat.ID {
			return "", "", task{}, nil
		}
		field, rest := commandWord(tail)
		gid, err := strconv.ParseInt(field, 10, 64)
		if err != nil || gid >= 0 {
			return "", "", task{}, nil
		}
		group = gid
		tail = strings.TrimSpace(rest)
	case "group", "supergroup":
		if group >= 0 {
			return "", "", task{}, nil
		}
	default:
		return "", "", task{}, nil
	}
	chat, err := r.repo.ResolveChatOwner(ctx, group)
	if errors.Is(err, tenantstore.ErrNotFound) {
		return "", "", task{}, nil
	}
	if err != nil {
		return "", "", task{}, err
	}
	if !chat.Enabled || (chat.ChatType != tenant.ChatTypeGroup && chat.ChatType != tenant.ChatTypeSupergroup) {
		return "", "", task{}, nil
	}
	if publicAI {
		return r.routeAssistantPublicAI(ctx, m, *chat, tail)
	}
	if m.Chat.Type == "private" {
		sub, err := r.linkedActor(ctx, chat.TenantID, chat.CommunityID, m.From.ID)
		if err != nil {
			return "", "", task{}, err
		}
		if sub == nil || rbac.Authorize(*sub, rbac.PermAnalyticsRead, rbac.Resource{TenantID: chat.TenantID, CommunityID: chat.CommunityID}) != nil {
			return "", "", task{}, nil
		}
	}
	t := task{User: m.From.ID, Asset: chat.ID, Community: chat.CommunityID, ChatID: group, MessageID: m.ID, Destination: m.Chat.ID, Topic: m.Thread, Command: "help"}
	if name == "/help" {
		return "assistant", chat.TenantID, t, nil
	}
	alias, q := commandWord(tail)
	if !aliasRE.MatchString(alias) || question && (q == "" || len(q) > 4096) || name == "/summary" && q != "" {
		return "assistant", chat.TenantID, t, nil
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: chat.TenantID, CommunityID: chat.CommunityID})
	gs, err := r.AssistantGrants(ctx, *chat)
	if err != nil {
		return "", "", task{}, err
	}
	for _, g := range gs {
		if g.Current && m.Date >= g.GrantedAt && m.Thread >= 0 && g.Alias == alias && (question && g.Ask || name == "/summary" && g.Summary) {
			t.Command = strings.TrimPrefix(name, "/")
			t.Alias = g.Alias
			t.GrantVersion = g.Version
			t.Question = q
			return "assistant", chat.TenantID, t, nil
		}
	}
	return "assistant", chat.TenantID, t, nil
}

// The tenant lock serializes request-window admission with duplicate delivery
// detection. Rejected requests retain only the normal empty Telegram receipt.
func (r *Runtime) enqueueAsk(ctx context.Context, update int64, tid, query string, t task, payload string) error {
	tx, err := r.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if r.qaWebhookKeys != nil {
		if e := r.lockQAReceiver(ctx, tx); e != nil {
			return e
		}
	}
	activeTenant, err := r.lockActiveInboxTenant(ctx, tx, tid, true)
	if err != nil || !activeTenant {
		return err
	}
	var found int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM telegram_webhook_inbox WHERE account_id=? AND bot_id=? AND update_id=?`, r.account, r.botID, update).Scan(&found)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	minute := r.now().Unix() / 60
	blocked := false
	for _, limit := range []struct {
		actor int64
		n     int
	}{{0, 24}, {t.User, 4}} {
		var count int
		err = tx.QueryRowContext(ctx, `SELECT used FROM assistant_request_windows WHERE tenant_id=? AND bot_id=? AND actor_id=? AND minute=?`, tid, r.botID, limit.actor, minute).Scan(&count)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if count >= limit.n {
			blocked = true
			break
		}
	}
	var active int
	if !blocked {
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM telegram_webhook_inbox WHERE account_id=? AND bot_id=? AND tenant_id=? AND kind='assistant' AND status IN ('pending','working','sending')`, r.account, r.botID, tid).Scan(&active); err != nil {
			return err
		}
		blocked = active >= 32
	}
	state := "pending"
	kind := "assistant"
	partition := "ai:" + tid
	if blocked {
		state = "limited"
		kind = ""
		payload = ""
		partition = ""
	} else {
		ins := `INSERT INTO assistant_request_windows(tenant_id,bot_id,actor_id,minute,used) VALUES(?,?,?,?,1)`
		if r.dialect == database.DialectMySQL {
			ins += " ON DUPLICATE KEY UPDATE used=used+1"
		} else {
			ins += " ON CONFLICT(tenant_id,bot_id,actor_id,minute) DO UPDATE SET used=used+1"
		}
		for _, actor := range []int64{0, t.User} {
			if _, err = tx.ExecContext(ctx, ins, tid, r.botID, actor, minute); err != nil {
				return err
			}
		}
	}
	now := r.now().UnixMilli()
	_, err = tx.ExecContext(ctx, query, r.account, r.botID, update, tid, partition, kind, payload, state, now, now)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err == nil && !blocked {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
	return err
}

func (r *Runtime) assistantGrant(ctx context.Context, e entry) (AssistantGrant, tenant.Context, error) {
	chat, err := r.repo.ResolveChatOwner(ctx, e.body.ChatID)
	if err != nil {
		return AssistantGrant{}, tenant.Context{}, err
	}
	if !chat.Enabled || chat.ID != e.body.Asset || chat.TenantID != e.tenant || chat.CommunityID != e.body.Community {
		return AssistantGrant{}, tenant.Context{}, ErrAssistantGrant
	}
	tc := tenant.Context{TenantID: e.tenant, CommunityID: chat.CommunityID, ActorID: "tg:" + formatID(e.body.User), Locale: "zh-CN"}
	grants, err := r.AssistantGrants(tenant.WithContext(ctx, tc), *chat)
	if err != nil {
		return AssistantGrant{}, tc, err
	}
	var g AssistantGrant
	for _, item := range grants {
		if item.Current && item.Alias == e.body.Alias && item.Version == e.body.GrantVersion {
			g = item
			break
		}
	}
	if g.Version == "" || !(assistantQuestion(e.body.Command) && g.Ask || e.body.Command == "summary" && g.Summary) {
		return g, tc, ErrAssistantGrant
	}
	right, err := r.liveMember(ctx, g.GroupChat, e.body.User)
	if err != nil {
		return g, tc, err
	}
	tc.Locale = g.Locale
	if g.Audience == "admins" || e.body.Command == "summary" {
		linked, err := r.liveAdmin(ctx, g.Tenant, g.Community, g.GroupChat, e.body.User, g.Policy, right, rbac.PermCommunityManage)
		if err != nil {
			return g, tc, err
		}
		if linked == nil {
			return g, tc, rbac.ErrForbidden
		}
		tc.ActorID = linked.UserID
	} else if e.body.Destination > 0 {
		linked, err := r.linkedActor(ctx, g.Tenant, g.Community, e.body.User)
		if err != nil {
			return g, tc, err
		}
		if linked == nil || rbac.Authorize(*linked, rbac.PermAnalyticsRead, rbac.Resource{TenantID: g.Tenant, CommunityID: g.Community}) != nil {
			return g, tc, rbac.ErrForbidden
		}
		tc.ActorID = linked.UserID
	}
	return g, tc, nil
}

func denied(err error) bool {
	return errors.Is(err, ErrAssistantGrant) || errors.Is(err, tenantstore.ErrNotFound) || errors.Is(err, rbac.ErrForbidden) || errors.Is(err, rbac.ErrNotTelegramAdmin) || errors.Is(err, rbac.ErrPlatformUserRequired) || errors.Is(err, tenant.ErrCrossTenantAccess)
}

func (r *Runtime) runAssistant(parent context.Context, e entry) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := make(chan struct{})
	defer close(stop)
	go r.keepAssistantLease(ctx, e, cancel, stop)
	if e.body.Command == assistantPublicSearchCommand {
		return r.runAssistantPublicSearch(ctx, parent, e)
	}
	if e.body.Command == assistantPublicAICommand {
		return r.runAssistantPublicAI(ctx, parent, e)
	}
	if e.body.Command == "help" {
		key := "assistant.help"
		if r.AssistantIndexSearchEnabled() {
			key = "assistant.help_search"
		}
		return r.genericReply(ctx, parent, e, key)
	}
	g, tc, err := r.assistantGrant(ctx, e)
	if err != nil {
		if denied(err) {
			return r.finish(parent, e, "rejected")
		}
		return r.retry(parent, e)
	}
	ctx = tenant.WithContext(ctx, tc)
	reply, exists, err := r.loadReply(ctx, e)
	if !exists && err == nil && e.body.Command == "search" {
		return r.runAssistantIndexSearch(ctx, parent, e, g, tc)
	}
	if !exists && err == nil {
		claimed, waiting, err := r.assistantAccounting(ctx, e)
		if err != nil {
			return r.retry(parent, e)
		}
		if waiting {
			return r.deferEntry(parent, e, assistantAccountingRetry, false)
		}
		if claimed {
			return r.finish(parent, e, "unknown")
		}
		if r.assistantEngine == nil {
			return r.retry(parent, e)
		}
		if e.body.Destination > 0 {
			locale, err := r.privateAssistantLocale(ctx, e)
			if err != nil {
				return r.retry(parent, e)
			}
			tc.Locale, g.Locale = locale, locale
			ctx = tenant.WithContext(ctx, tc)
		}
		verify := func(check context.Context) error { _, _, err := r.assistantGrant(check, e); return err }
		answerErr := r.assistantEngine.AnswerTelegram(ctx, g, e.body.Command, e.body.Question, r.assistantRequestKey(e), verify, r.assistantCheckpoint(e))
		waitForAccounting := errors.Is(answerErr, billing.ErrInferenceAccounting) || errors.Is(answerErr, billing.ErrCallAlreadyClaimed)
		if answerErr != nil && !waitForAccounting {
			if denied(answerErr) {
				return r.finish(parent, e, "rejected")
			}
			key := "assistant.failure"
			if errors.Is(answerErr, knowledgearchive.ErrNoSources) {
				key = "assistant.no_sources"
			}
			if errors.Is(answerErr, billing.ErrPriceChanged) {
				key = "assistant.price_changed"
			}
			if _, err := r.storeReply(ctx, e, i18n.TLang(tc.Locale, key, nil), nil); err != nil {
				return r.retry(parent, e)
			}
		}
		reply, exists, err = r.loadReply(ctx, e)
		if err == nil && !exists && waitForAccounting {
			_, waiting, err := r.assistantAccounting(ctx, e)
			if err != nil {
				return r.retry(parent, e)
			}
			if waiting {
				return r.deferEntry(parent, e, assistantAccountingRetry, false)
			}
		}
	}
	if errors.Is(err, errInvalidAssistantReply) {
		return r.finish(parent, e, "unknown")
	}
	if err != nil {
		return r.retry(parent, e)
	}
	if !exists {
		return r.finish(parent, e, "unknown")
	}
	if reply.awaitingLedger {
		return r.deferEntry(parent, e, assistantAccountingRetry, false)
	}
	return r.deliverAssistant(ctx, parent, e, reply)
}

func (r *Runtime) privateAssistantLocale(ctx context.Context, e entry) (string, error) {
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: e.tenant})
	row, err := r.db.Scoped().QueryRowContext(ctx, `SELECT COALESCE(u.locale,''),t.default_locale FROM tenants t
 LEFT JOIN user_identities i ON i.provider='telegram_oidc' AND i.subject=?
 LEFT JOIN tenant_members m ON m.tenant_id=? AND m.user_id=i.user_id AND m.status='active'
 LEFT JOIN platform_users u ON u.id=m.user_id AND u.status='active'
 WHERE t.id=?`, formatID(e.body.User), e.tenant, e.tenant)
	if err != nil {
		return "", err
	}
	var personal, tenantDefault string
	if err = row.Scan(&personal, &tenantDefault); err != nil {
		return "", err
	}
	return i18n.ResolvePersonalLocale(personal, "", tenantDefault, ""), nil
}

func (r *Runtime) genericReply(ctx, parent context.Context, e entry, key string) error {
	// Help contains no private evidence. A forwarded, unbound or anonymous actor cannot enter this route.
	group, err := r.repo.ResolveChatOwner(ctx, e.body.ChatID)
	if errors.Is(err, tenantstore.ErrNotFound) || err == nil && (!group.Enabled || group.ID != e.body.Asset || group.TenantID != e.tenant) {
		return r.finish(parent, e, "rejected")
	}
	if err != nil {
		return r.retry(parent, e)
	}
	if _, err = r.liveMember(ctx, e.body.ChatID, e.body.User); err != nil {
		if denied(err) {
			return r.finish(parent, e, "rejected")
		}
		return r.retry(parent, e)
	}
	var locale string
	if e.body.Destination > 0 {
		locale, err = r.privateAssistantLocale(ctx, e)
	} else {
		err = r.db.Raw().QueryRowContext(ctx, `SELECT locale FROM communities WHERE tenant_id=? AND id=?`, e.tenant, e.body.Community).Scan(&locale)
	}
	if err != nil {
		return r.retry(parent, e)
	}
	reply := i18n.TLang(locale, key, nil)
	if e.body.Command == "help" && r.AssistantPublicSearchEnabled() {
		reply += "\n" + i18n.TLang(locale, "assistant.public_search_usage", nil)
	}
	if e.body.Command == "help" && r.AssistantPublicAIEnabled() {
		reply += "\n" + i18n.TLang(locale, "assistant.public_ai_usage", nil)
	}
	return r.sendAssistantPart(ctx, parent, e, savedReply{text: reply, count: 1}, ratelimit.PriorityInteractive)
}
func (r *Runtime) deliverAssistant(ctx, parent context.Context, e entry, reply savedReply) error {
	g, tc, err := r.assistantGrant(ctx, e)
	if err != nil {
		if denied(err) {
			return r.finish(parent, e, "rejected")
		}
		return r.retry(parent, e)
	}
	if len(reply.refs) > 0 {
		if r.assistantEngine == nil {
			return r.retry(parent, e)
		}
		if err := r.assistantEngine.CheckTelegramSource(ctx, g.SourceChat); err != nil {
			if denied(err) {
				return r.finish(parent, e, "rejected")
			}
			return r.retry(parent, e)
		}
		scoped := knowledgearchive.ForTelegram(tenant.WithContext(ctx, tc))
		var sources []knowledgearchive.Source
		if e.body.Command == "search" && reply.indexRevision > 0 {
			sources, err = r.archive.ChannelIndexSources(scoped, g.channel(), g.ChannelVersion, reply.indexRevision, len(reply.refs), reply.refs)
		} else {
			sources, err = r.archive.ChannelSources(scoped, g.channel(), g.ChannelVersion, assistantQuestion(e.body.Command), len(reply.refs), reply.refs)
		}
		if err != nil || len(sources) != len(reply.refs) {
			if err != nil && !errors.Is(err, knowledgearchive.ErrNoSources) && !errors.Is(err, knowledgearchive.ErrChannelAIDisabled) {
				return r.retry(parent, e)
			}
			return r.finish(parent, e, "rejected")
		}
	}
	return r.sendAssistantPart(ctx, parent, e, reply, ratelimit.PriorityAI)
}
func (r *Runtime) sendAssistantPart(ctx, parent context.Context, e entry, reply savedReply, priority ratelimit.Priority) error {
	wait, err := r.reserveSend(ctx, e.tenant, e.body.Destination, priority, 1)
	if err != nil {
		return r.retry(parent, e)
	}
	if wait > 0 {
		return r.deferEntry(parent, e, wait, false)
	}
	res, err := r.db.Raw().ExecContext(ctx, `UPDATE telegram_webhook_inbox SET status='sending',available_at=? WHERE tenant_id=? AND account_id=? AND bot_id=? AND update_id=? AND status='working' AND lease_id=?`, r.now().Add(time.Minute).UnixMilli(), e.tenant, r.account, r.botID, e.id, e.lease)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if n != 1 || err != nil {
		return err
	}
	part := reply.text
	args := map[string]any{"chat_id": e.body.Destination, "text": part, "protect_content": true, "link_preview_options": map[string]bool{"is_disabled": true}, "reply_parameters": map[string]int64{"message_id": e.body.MessageID}}
	if e.body.Command != assistantPublicSearchCommand && e.body.Command != assistantPublicAICommand && strings.Contains(part, "||") {
		text, spans := mtproto.ParseMarkdownSpans(part)
		if slices.ContainsFunc(spans, func(span mtproto.EntitySpan) bool { return span.Kind == "spoiler" }) {
			args["text"], args["entities"] = text, distribution.BotAPIEntities(spans)
		}
	}
	if e.body.Topic > 0 {
		args["message_thread_id"] = e.body.Topic
	}
	var receipt messageReceipt
	err = r.sendUnderGrant(ctx, e, reply, args, &receipt)
	if err != nil {
		if errors.Is(err, ErrAssistantGrant) {
			return r.finish(parent, e, "rejected")
		}
		var pre localDeliveryError
		if errors.As(err, &pre) {
			return r.retry(parent, e)
		}
		var flood *tg.RetryAfterError
		if errors.As(err, &flood) {
			d := max(time.Second, time.Duration(min(flood.RetryAfter, 86400)*float64(time.Second)))
			if err := r.floodWait(parent, e.body.Destination, d); err != nil {
				return err
			}
			return r.deferEntry(parent, e, d, true)
		}
		if rejected(err) {
			return r.finish(parent, e, "rejected")
		}
		return r.finish(parent, e, "unknown")
	}
	if receipt.ID <= 0 {
		return r.finish(parent, e, "unknown")
	}
	if reply.part+1 == reply.count {
		return r.finish(parent, e, "done")
	}
	tx, err := r.db.Raw().BeginTx(parent, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err = tx.ExecContext(parent, `UPDATE telegram_webhook_inbox SET status='pending',available_at=?,lease_id='' WHERE tenant_id=? AND account_id=? AND bot_id=? AND update_id=? AND status='sending' AND lease_id=?`, r.now().UnixMilli(), e.tenant, r.account, r.botID, e.id, e.lease)
	if err != nil {
		return err
	}
	n, err = res.RowsAffected()
	if err != nil || n != 1 {
		return err
	}
	res, err = tx.ExecContext(parent, `UPDATE assistant_replies SET next_part=next_part+1 WHERE tenant_id=? AND bot_id=? AND update_id=? AND next_part=?`, e.tenant, r.botID, e.id, reply.part)
	if err != nil {
		return err
	}
	n, err = res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrAssistantConflict
	}
	return tx.Commit()
}
func (r *Runtime) keepAssistantLease(ctx context.Context, e entry, cancel context.CancelFunc, stop <-chan struct{}) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-tick.C:
			until := r.now().Add(time.Minute).UnixMilli()
			res, err := r.db.Raw().ExecContext(ctx, `UPDATE telegram_webhook_inbox SET available_at=? WHERE account_id=? AND bot_id=? AND tenant_id=? AND update_id=? AND lease_id=? AND status IN ('working','sending')`, until, r.account, r.botID, e.tenant, e.id, e.lease)
			if err != nil {
				cancel()
				return
			}
			n, err := res.RowsAffected()
			if err != nil || n != 1 {
				cancel()
				return
			}
			res, err = r.db.Raw().ExecContext(ctx, `UPDATE telegram_webhook_partitions SET lease_until=? WHERE account_id=? AND bot_id=? AND partition_key=? AND lease_id=?`, until, r.account, r.botID, e.partition, e.lease)
			if err != nil {
				cancel()
				return
			}
			n, err = res.RowsAffected()
			if err != nil || n != 1 {
				cancel()
				return
			}
		}
	}
}
