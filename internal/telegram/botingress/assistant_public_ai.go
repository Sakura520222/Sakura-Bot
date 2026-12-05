// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
)

const assistantPublicAICommand = "ai_search_public"

// AssistantPublicAIPlanCheckpoint saves a validated search query in the same
// transaction as provider usage. An empty query represents an invalid plan.
type AssistantPublicAIPlanCheckpoint func(context.Context, *database.TenantTx, string, string) error
type AssistantPublicAIPlanner func(ctx context.Context, rawQuery, key string, authorize func(context.Context) error, checkpoint AssistantPublicAIPlanCheckpoint) error
type AssistantPublicAISearch func(context.Context, string, int) (AssistantPublicAISearchResult, error)

type AssistantPublicAIHit struct{ Kind, Title, Excerpt, URL string }
type AssistantPublicAISearchResult struct {
	Items   []AssistantPublicAIHit
	Partial bool
}

func (r *Runtime) UseAssistantPublicAIPlanner(plan AssistantPublicAIPlanner, search AssistantPublicAISearch) {
	r.assistantPublicAIPlanner, r.assistantPublicAISearch = plan, search
}

func (r *Runtime) AssistantPublicAIEnabled() bool {
	return r != nil && r.assistantPublicAIPlanner != nil && r.assistantPublicAISearch != nil
}

func validPublicAIQuery(query string) bool {
	return query != "" && utf8.ValidString(query) && utf8.RuneCountInString(query) <= 512 && strings.TrimSpace(query) == query &&
		strings.IndexFunc(query, unicode.IsControl) < 0
}

func (r *Runtime) routeAssistantPublicAI(ctx context.Context, m *message, group tenant.ManagedChat, query string) (string, string, task, error) {
	if !r.AssistantPublicAIEnabled() || m.Thread < 0 {
		return "", "", task{}, nil
	}
	job := task{User: m.From.ID, ChatID: group.TelegramChatID, Destination: m.Chat.ID, MessageID: m.ID,
		Topic: m.Thread, Command: assistantPublicAICommand, Asset: group.ID, Community: group.CommunityID}
	if validPublicAIQuery(query) {
		job.Question = query
	}
	payer, err := r.publicAIPayer(ctx, group.TenantID, job)
	if denied(err) {
		return "", "", task{}, nil
	}
	if err != nil {
		return "", "", task{}, err
	}
	job.PublicAIActor = payer.ActorID
	return "assistant", group.TenantID, job, nil
}

func (r *Runtime) publicAIPayer(ctx context.Context, tid string, job task) (tenant.Context, error) {
	scope := tenant.Context{TenantID: tid, CommunityID: job.Community}
	if tid == "" || job.Asset == "" || job.Community == "" || job.ChatID >= 0 || job.User <= 0 ||
		job.Destination != job.User && job.Destination != job.ChatID {
		return scope, ErrAssistantGrant
	}
	ctx = tenant.WithContext(ctx, scope)
	row, err := r.db.Scoped().QueryRowContext(ctx, `SELECT u.id,m.role,u.locale,t.default_locale,c.locale
		FROM tenants t JOIN communities c ON c.tenant_id=t.id AND c.id=?
		JOIN managed_chats a ON a.tenant_id=t.id AND a.community_id=c.id AND a.id=? AND a.telegram_chat_id=?
			AND a.enabled=TRUE AND a.chat_type IN ('group','supergroup')
		JOIN tenant_members m ON m.tenant_id=t.id AND m.status='active'
		JOIN platform_users u ON u.id=m.user_id AND u.status='active'
		JOIN user_identities i ON i.user_id=u.id AND i.provider='telegram_oidc' AND i.subject=?
		WHERE t.id=? AND t.status='active'`, job.Community, job.Asset, job.ChatID, formatID(job.User), tid)
	if err != nil {
		return scope, err
	}
	var role, personal, fallback, community string
	if err = row.Scan(&scope.ActorID, &role, &personal, &fallback, &community); errors.Is(err, sql.ErrNoRows) {
		return scope, ErrAssistantGrant
	} else if err != nil {
		return scope, err
	}
	if job.PublicAIActor != "" && scope.ActorID != job.PublicAIActor {
		return scope, ErrAssistantGrant
	}
	scope.Roles = []string{role}
	if err := rbac.Authorize(rbac.Subject{UserID: scope.ActorID, TenantID: tid, Roles: scope.Roles, Authenticated: true},
		rbac.PermBYOKManage, rbac.Resource{TenantID: tid, CommunityID: job.Community}); err != nil {
		return scope, err
	}
	scope.Locale = community
	if job.Destination > 0 {
		scope.Locale = i18n.ResolvePersonalLocale(personal, "", fallback, "")
	}
	return scope, nil
}

func (r *Runtime) publicAIAuthority(ctx context.Context, e entry) (tenant.Context, error) {
	if e.body.PublicAIActor == "" {
		return tenant.Context{}, ErrAssistantGrant
	}
	scope, err := r.publicAIPayer(ctx, e.tenant, e.body)
	if err != nil {
		return scope, err
	}
	_, err = r.liveMember(ctx, e.body.ChatID, e.body.User)
	return scope, err
}

type publicAIPlan struct {
	Query string `json:"public_ai_plan"`
}

func (r *Runtime) publicAIPlanCheckpoint(e entry) AssistantPublicAIPlanCheckpoint {
	return func(ctx context.Context, tx *database.TenantTx, callID, query string) error {
		if tx == nil || tx.TenantID() != e.tenant || len(callID) != 32 || query != "" && !validPublicAIQuery(query) {
			return errInvalidAssistantReply
		}
		if err := r.lockAssistantReplyLease(ctx, tx, e); err != nil {
			return err
		}
		payload, err := json.Marshal(publicAIPlan{Query: query})
		if err != nil {
			return err
		}
		return r.writeReply(ctx, tx.ExecContext, e, assistantReplyWrite{inline: assistantBilledReply, evidence: string(payload)}, callID)
	}
}

func (r *Runtime) loadPublicAIPlan(ctx context.Context, e entry) (query string, found, waiting bool, err error) {
	var marker, data string
	var ledger sql.NullString
	err = r.db.Raw().QueryRowContext(ctx, `SELECT r.chunks,r.evidence,c.state FROM assistant_replies r
		LEFT JOIN billing_exposures b ON b.tenant_id=r.tenant_id AND b.id=r.billing_call_id AND b.idempotency_key=?
		LEFT JOIN billing_inference_calls c ON c.tenant_id=b.tenant_id AND c.id=b.id
		WHERE r.tenant_id=? AND r.bot_id=? AND r.update_id=? AND r.expires_at>?`,
		billing.TelegramPublicSearchPlanLedgerKey(r.assistantRequestKey(e)), e.tenant, r.botID, e.id, r.now().UnixMilli()).Scan(&marker, &data, &ledger)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	if marker != assistantBilledReply || !ledger.Valid {
		return "", true, false, errInvalidAssistantReply
	}
	if ledger.String == "ready" {
		return "", true, true, nil
	}
	var plan struct {
		Query *string `json:"public_ai_plan"`
	}
	if ledger.String != "settled" || json.Unmarshal([]byte(data), &plan) != nil || plan.Query == nil ||
		*plan.Query != "" && !validPublicAIQuery(*plan.Query) {
		return "", true, false, errInvalidAssistantReply
	}
	return *plan.Query, true, false, nil
}

func (r *Runtime) runAssistantPublicAI(ctx, parent context.Context, e entry) error {
	scope, err := r.publicAIAuthority(ctx, e)
	if denied(err) {
		return r.finish(parent, e, "rejected")
	}
	if err != nil {
		return r.retry(parent, e)
	}
	ctx = tenant.WithContext(ctx, scope)
	respond := func(key string) error {
		return r.sendAssistantPart(ctx, parent, e, savedReply{text: i18n.TLang(scope.Locale, key, nil), count: 1}, ratelimit.PriorityAI)
	}
	if !r.AssistantPublicAIEnabled() {
		return respond("assistant.public_ai_unavailable")
	}
	if !validPublicAIQuery(e.body.Question) {
		return respond("assistant.public_ai_usage")
	}
	plan, exists, waiting, err := r.loadPublicAIPlan(ctx, e)
	if !exists && err == nil {
		ledgerKey := billing.TelegramPublicSearchPlanLedgerKey(r.assistantRequestKey(e))
		claimed, pending, accountingErr := r.assistantAccountingForKey(ctx, e, ledgerKey)
		if accountingErr != nil {
			return r.retry(parent, e)
		}
		if pending {
			return r.deferEntry(parent, e, assistantAccountingRetry, false)
		}
		if claimed {
			return respond("assistant.public_ai_unavailable")
		}
		verify := func(check context.Context) error { _, err := r.publicAIAuthority(check, e); return err }
		planErr := r.assistantPublicAIPlanner(ctx, e.body.Question, r.assistantRequestKey(e), verify, r.publicAIPlanCheckpoint(e))
		if denied(planErr) {
			return r.finish(parent, e, "rejected")
		}
		plan, exists, waiting, err = r.loadPublicAIPlan(ctx, e)
		if err == nil && !exists && (errors.Is(planErr, billing.ErrInferenceAccounting) || errors.Is(planErr, billing.ErrCallAlreadyClaimed)) {
			_, pending, accountingErr = r.assistantAccountingForKey(ctx, e, ledgerKey)
			if accountingErr != nil {
				return r.retry(parent, e)
			}
			if pending {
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
	if waiting {
		return r.deferEntry(parent, e, assistantAccountingRetry, false)
	}
	if !exists || plan == "" {
		return respond("assistant.public_ai_unavailable")
	}
	result, err := r.assistantPublicAISearch(ctx, plan, assistantPublicSearchLimit)
	if err != nil {
		return respond("assistant.public_ai_unavailable")
	}
	// The durable checkpoint contains only the plan. Any rate-limit retry
	// fetches new public results, including a fresh consent and evidence check.
	reply := formatAssistantPublicAI(scope.Locale, result)
	return r.sendAssistantPart(ctx, parent, e, savedReply{text: reply, count: 1}, ratelimit.PriorityAI)
}

var publicAINewsPath = regexp.MustCompile(`^/wiki/-?[0-9]+/page/[A-Za-z0-9_-]+$`)
var publicAIContributionPath = regexp.MustCompile(`^/w/[a-z0-9_-]+/pages/[a-z0-9_-]+$`)

func assistantPublicAILink(hit AssistantPublicAIHit) string {
	if hit.Kind == "channel_post" {
		return assistantPublicLink(hit.URL)
	}
	u, err := url.Parse(hit.URL)
	if err != nil || len(hit.URL) > 240 || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return ""
	}
	switch hit.Kind {
	case "news":
		if publicAINewsPath.MatchString(u.Path) {
			return u.String()
		}
	case "contribution":
		if publicAIContributionPath.MatchString(u.Path) {
			return u.String()
		}
	}
	return ""
}

func formatAssistantPublicAI(locale string, result AssistantPublicAISearchResult) string {
	items := make([]AssistantPublicSearchHit, 0, min(len(result.Items), assistantPublicSearchLimit))
	for _, hit := range result.Items {
		if link := assistantPublicAILink(hit); link != "" {
			items = append(items, AssistantPublicSearchHit{Title: hit.Title, Excerpt: hit.Excerpt, URL: link})
			if len(items) == assistantPublicSearchLimit {
				break
			}
		}
	}
	return formatAssistantPublicCitations(locale, items, result.Partial, "assistant.public_ai_results", "assistant.public_ai_empty")
}
