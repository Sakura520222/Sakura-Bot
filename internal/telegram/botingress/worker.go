// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

const (
	maxAttempts           = 10
	safetyInboxKind       = "i.kind IN ('guard','appeal_ban_change')"
	interactiveInboxKinds = "i.kind IN ('picker','selection','agent_preview','agent_decision','guard_review','payment_support','appeal_start','appeal_submit')"
)

type entry struct {
	partition                   string
	id, created                 int64
	kind, tenant, status, lease string
	attempts                    int
	body                        task
}

func (r *Runtime) Run(ctx context.Context) error {
	if r.qaWebhookKeys != nil {
		return ErrQATransport
	}
	if r.mainInbox != nil {
		return r.runConcurrentInbox(ctx)
	}
	return r.consumeInbox(ctx, true)
}
func (r *Runtime) consumeInbox(ctx context.Context, allowRegistration bool) error {
	ctx = logging.WithOperation(ctx, "", r.account)
	timer := time.NewTimer(0)
	defer timer.Stop()
	var cleanup, nextRegister time.Time
	registered := !allowRegistration || r.publicURL == ""
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.wake:
		case <-timer.C:
		}
		now := r.now()
		if !registered && !now.Before(nextRegister) {
			err := r.register(ctx)
			switch {
			case err == nil:
				registered = true
				r.logger.InfoContext(ctx, "Telegram Webhook 已注册")
			case errors.Is(err, originalwebhook.ErrWebhookInactive):
				// The main process activates the cutover after its RPC client connects.
				nextRegister = now.Add(time.Second)
			default:
				r.logger.WarnContext(ctx, "Telegram Webhook 注册失败，稍后重试")
				nextRegister = now.Add(time.Minute)
			}
		}
		if !now.Before(cleanup) {
			if err := r.prune(ctx); err != nil && ctx.Err() == nil {
				r.logger.WarnContext(ctx, "Telegram Webhook 队列清理失败")
			}
			cleanup = now.Add(time.Minute)
		}
		worked, err := r.ProcessOne(ctx)
		delay := time.Second
		if err == nil && worked {
			delay = time.Millisecond
		}
		timer.Reset(delay)
	}
}

// A worker can reclaim a dead replica's 'working' lease. An interrupted
// sendMessage is different: Telegram offers no idempotency key. If the
// response or receipt is lost, keep an 'unknown' receipt and do not resend.
func (r *Runtime) ProcessOne(ctx context.Context) (bool, error) {
	if r.qaWebhookKeys != nil {
		return r.processOne(ctx, " AND i.kind<>'qa_legacy'")
	}
	return r.processOne(ctx, "")
}
func (r *Runtime) processOne(ctx context.Context, kindFilter string, filterArgs ...any) (worked bool, err error) {
	var e entry
	ctx = logging.WithOperation(ctx, "", r.account)
	defer func() {
		if err != nil && ctx.Err() == nil && r.logger != nil {
			r.logger.WarnContext(ctx, "Telegram Webhook 消费暂缓", "kind", e.kind, "error_type", fmt.Sprintf("%T", err))
		}
	}()
	now := r.now().UnixMilli()
	args := append([]any{r.account, r.botID, now}, filterArgs...)
	if r.mainInbox != nil {
		for _, tenant := range r.mainInbox.saturated() {
			kindFilter += " AND i.tenant_id<>?"
			args = append(args, tenant)
		}
	}
	args = append(args, now)
	err = r.db.Raw().QueryRowContext(ctx, `SELECT i.update_id,i.status,i.partition_key,i.kind,i.tenant_id FROM telegram_webhook_inbox i
        LEFT JOIN telegram_dispatch_turns turn ON turn.account_id=i.account_id AND turn.bot_id=i.bot_id AND turn.tenant_id=i.tenant_id
        WHERE i.account_id=? AND i.bot_id=? AND i.status IN ('pending','working','sending') AND i.available_at<=?`+kindFilter+`
        AND (i.tenant_id='' OR (i.partition_key NOT LIKE 'asset:%' AND i.partition_key NOT LIKE 'ai:%')
           OR EXISTS (SELECT 1 FROM tenants t WHERE t.id=i.tenant_id AND t.status='active'))
        AND NOT EXISTS (SELECT 1 FROM telegram_webhook_partitions p WHERE p.account_id=i.account_id AND p.bot_id=i.bot_id AND p.partition_key=i.partition_key AND p.lease_until>?)
        AND NOT EXISTS (SELECT 1 FROM telegram_webhook_inbox prev WHERE prev.account_id=i.account_id AND prev.bot_id=i.bot_id
           AND prev.partition_key=i.partition_key AND prev.update_id<i.update_id AND prev.status IN ('pending','working','sending'))
        ORDER BY CASE WHEN `+safetyInboxKind+` THEN 0 WHEN `+interactiveInboxKinds+` THEN 1 WHEN i.kind IN ('assistant','qa_legacy') THEN 2 ELSE 3 END,
          COALESCE(turn.served_at,0),i.available_at,i.update_id LIMIT 1`, args...).Scan(&e.id, &e.status, &e.partition, &e.kind, &e.tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if r.mainInbox != nil {
		// Another consumer may have taken the final slot after the query.
		if !r.mainInbox.acquire(e.tenant) {
			return false, nil
		}
		defer r.mainInbox.release(e.tenant)
	}
	ctx = logging.WithOperation(ctx, r.inboxTraceID(e.id), r.account)
	e.lease = database.NewUUIDv7Hex()
	locked, err := r.acquirePartition(ctx, e, now)
	if err != nil || !locked {
		return false, err
	}
	defer r.releasePartition(ctx, e)
	if e.kind == "qa_legacy" && r.qaConsumer != "" {
		claimed, err := r.claimQAChat(ctx, e.partition)
		if err != nil || !claimed {
			return false, err
		}
	}
	if e.status == "sending" {
		_, err = r.db.Raw().ExecContext(ctx, `UPDATE telegram_webhook_inbox SET status='unknown',payload='',lease_id='' WHERE account_id=? AND bot_id=? AND update_id=? AND status='sending' AND available_at<=?`, r.account, r.botID, e.id, now)
		return true, err
	}
	result, err := r.db.Raw().ExecContext(ctx, `UPDATE telegram_webhook_inbox SET status='working',lease_id=?,available_at=?
        WHERE account_id=? AND bot_id=? AND update_id=? AND status IN ('pending','working') AND available_at<=?`,
		e.lease, r.now().Add(time.Minute).UnixMilli(), r.account, r.botID, e.id, now)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	var raw string
	err = r.db.Raw().QueryRowContext(ctx, `SELECT created_at,kind,tenant_id,payload,attempts FROM telegram_webhook_inbox
        WHERE account_id=? AND bot_id=? AND update_id=? AND lease_id=?`, r.account, r.botID, e.id, e.lease).
		Scan(&e.created, &e.kind, &e.tenant, &raw, &e.attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	if err = json.Unmarshal([]byte(raw), &e.body); err != nil {
		return true, r.finish(ctx, e, "invalid")
	}
	var actor string
	if e.body.User > 0 {
		actor = "telegram:" + strconv.FormatInt(e.body.User, 10)
	}
	ctx = logging.WithSubject(ctx, e.tenant, e.body.Community, actor)
	if err = r.recordTurn(ctx, e.tenant); err != nil {
		return true, r.retry(ctx, e)
	}
	if r.now().Sub(time.UnixMilli(e.created)) > 24*time.Hour ||
		(e.kind == "picker" && r.now().Sub(time.UnixMilli(e.created)) > tenantstore.BindChallengeTTL) {
		return true, r.finish(ctx, e, "expired")
	}
	work, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if e.tenant != "" {
		var status string
		err := r.db.Raw().QueryRowContext(work, "SELECT status FROM tenants WHERE id=?", e.tenant).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return true, r.finish(ctx, e, "expired")
		}
		if err != nil {
			return true, r.retry(ctx, e)
		}
		if status != "active" {
			return true, r.deferEntry(ctx, e, time.Minute, false)
		}
	}
	if r.customOwner != "" {
		if e.tenant != r.customOwner || (e.kind != "picker" && e.kind != "selection" && e.kind != appealStart && e.kind != appealSubmit && e.kind != appealBanChange) {
			return true, r.finish(ctx, e, "invalid")
		}
		work = tenant.WithContext(work, tenant.Context{TenantID: r.customOwner})
	}
	if e.kind == "picker" {
		return true, r.sendPicker(work, e)
	}
	if e.kind == "payment_support" {
		return true, r.sendStarsSupport(work, e)
	}
	if r.account == "assistant" && e.kind == "assistant" {
		return true, r.runAssistant(ctx, e)
	}
	if r.account == "assistant" && e.kind == "qa_legacy" {
		return true, r.dispatchLegacyQA(ctx, e)
	}
	if e.kind == "guard_review" && (r.account == "main" || r.account == "main-native" || r.pollingAssistant) {
		return true, r.reviewInChat(work, ctx, e)
	}
	if e.kind == "agent_preview" || e.kind == "agent_decision" {
		return true, r.handleAgentApproval(work, ctx, e)
	}
	if e.kind == "guard" {
		return true, r.moderate(work, ctx, e)
	}
	if e.kind == appealStart || e.kind == appealSubmit || e.kind == appealBanChange {
		if r.guard == nil {
			return true, r.finish(ctx, e, "invalid")
		}
		return true, r.consumeManagedAppeal(work, ctx, e)
	}
	if (e.kind == "workflow_join" || e.kind == "guard_report") && r.flows != nil {
		return true, r.consumeSignal(work, ctx, e)
	}
	switch e.kind {
	case "selection":
		if e.tenant != "" {
			work = tenant.WithContext(work, tenant.Context{TenantID: e.tenant})
		}
		_, err = r.onboarding.RecordChatSelection(work, r.botID, e.body.User, e.body.RequestID, e.body.ChatID)
	case "archive":
		err = r.storeSource(work, e)
	default:
		return true, r.finish(ctx, e, "invalid")
	}
	if err != nil {
		return true, r.retry(ctx, e)
	}
	return true, r.finish(ctx, e, "done")
}

func (r *Runtime) storeSource(ctx context.Context, e entry) error {
	chat, err := r.repo.ResolveChatOwner(ctx, e.body.ChatID)
	if errors.Is(err, tenantstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if e.body.Source == nil || chat.ID != e.body.Asset || chat.TenantID != e.tenant || chat.CommunityID != e.body.Community || !chat.Enabled || chat.ChatType != tenant.ChatTypeChannel {
		return nil
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: e.tenant, CommunityID: e.body.Community, ActorID: "bot:" + r.account})
	err = r.archive.ApplyBotPost(ctx, *chat, e.id, *e.body.Source)
	if errors.Is(err, knowledgearchive.ErrArchiveChatUnavailable) {
		return nil
	}
	return err
}

func (r *Runtime) sendPicker(ctx context.Context, e entry) error {
	if e.body.Picker == nil || e.body.Picker.TenantID != e.tenant || e.body.User <= 0 {
		return r.finish(ctx, e, "invalid")
	}
	text, keyboard := botapi.PickerReply(*e.body.Picker)
	return r.sendPrivateReply(ctx, e, tg.DirectSendMessageParams{ChatID: e.body.User, Text: text, ReplyMarkup: keyboard, DisableWebPagePreview: true})
}
func (r *Runtime) sendPrivateReply(ctx context.Context, e entry, params tg.DirectSendMessageParams) error {
	return r.sendInteractiveReply(ctx, e, e.body.User, params)
}
func (r *Runtime) sendInteractiveReply(ctx context.Context, e entry, chatID int64, params tg.DirectSendMessageParams) error {
	return r.sendInteractiveReplyWithReceipt(ctx, e, chatID, params, nil)
}
func (r *Runtime) sendInteractiveReplyWithReceipt(ctx context.Context, e entry, chatID int64, params tg.DirectSendMessageParams, record func(context.Context, int64) error) error {
	wait, err := r.reserveSend(ctx, e.tenant, chatID, ratelimit.PriorityInteractive, 1)
	if err != nil {
		return r.retry(ctx, e)
	}
	if wait > 0 {
		return r.deferEntry(ctx, e, wait, false)
	}
	query := `UPDATE telegram_webhook_inbox SET status='sending',available_at=? WHERE account_id=? AND bot_id=? AND update_id=? AND status='working' AND lease_id=?`
	args := []any{r.now().Add(time.Minute).UnixMilli(), r.account, r.botID, e.id, e.lease}
	if r.customOwner != "" {
		query += ` AND EXISTS(SELECT 1 FROM tenant_custom_bots c JOIN tenants t ON t.id=c.tenant_id AND t.status='active'
			WHERE c.tenant_id=? AND c.bot_id=? AND c.generation=? AND c.status='active')`
		args = append(args, r.customOwner, r.botID, r.customGeneration)
	}
	res, err := r.db.Raw().ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	messageID, err := r.api.SendMessage(ctx, r.token, params)
	if err == nil {
		if messageID <= 0 {
			return r.finish(ctx, e, "unknown")
		}
		if record != nil {
			// On a lost receipt the inbox retains 'sending'. Reclaiming it must
			// never repeat a send that Telegram may already have delivered.
			if err := record(ctx, messageID); err != nil {
				return err
			}
		}
		return r.finish(ctx, e, "done")
	}
	var flood *tg.RetryAfterError
	var network *tg.NetworkAPIError
	var apiErr *tg.BotAPIError
	if errors.As(err, &flood) {
		delay := max(time.Second, time.Duration(min(flood.RetryAfter, 86400)*float64(time.Second)))
		if err := r.floodWait(ctx, chatID, delay); err != nil {
			return err
		}
		return r.deferEntry(ctx, e, delay, true)
	}
	if !errors.As(err, &network) && errors.As(err, &apiErr) && apiErr.ErrorCode >= 400 && apiErr.ErrorCode < 500 {
		return r.finish(ctx, e, "rejected")
	}
	return r.finish(ctx, e, "unknown")
}

func (r *Runtime) finish(ctx context.Context, e entry, state string) error {
	result, err := r.db.Raw().ExecContext(ctx, `UPDATE telegram_webhook_inbox SET status=?,payload='',lease_id='' WHERE account_id=? AND bot_id=? AND update_id=? AND lease_id=?`, state, r.account, r.botID, e.id, e.lease)
	if err == nil && r.account == "assistant" {
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n > 0 {
			_, err = r.db.Raw().ExecContext(ctx, `DELETE FROM assistant_replies WHERE tenant_id=? AND bot_id=? AND update_id=?`, e.tenant, r.botID, e.id)
			return err
		}
	}
	return err
}

func (r *Runtime) retry(ctx context.Context, e entry) error {
	return r.deferEntry(ctx, e, min(time.Second<<min(e.attempts, 8), 5*time.Minute), true)
}

func (r *Runtime) deferEntry(ctx context.Context, e entry, delay time.Duration, count bool) error {
	attempts := e.attempts
	if count {
		attempts++
	}
	state := "pending"
	if attempts >= maxAttempts {
		state = "failed"
	}
	_, err := r.db.Raw().ExecContext(ctx, `UPDATE telegram_webhook_inbox SET status=?,attempts=?,available_at=?,lease_id=''
        WHERE account_id=? AND bot_id=? AND update_id=? AND lease_id=?`, state, attempts, r.now().Add(delay).UnixMilli(), r.account, r.botID, e.id, e.lease)
	return err
}

func (r *Runtime) prune(ctx context.Context) error {
	if r.account == "main-native" {
		//nolint:tenantsql // Bounded metadata-only retention for the in-place transport; it does not read tenant message bodies.
		q := `DELETE FROM mtproto_ingress_receipts WHERE bot_id=? AND created_ms<?`
		if r.dialect == database.DialectMySQL {
			q += " LIMIT 5000"
		}
		if _, err := r.db.Raw().ExecContext(ctx, q, r.botID, r.now().Add(-7*24*time.Hour).UnixMilli()); err != nil {
			return err
		}
	}
	//nolint:tenantsql // Platform maintenance removes expired scheduling metadata or expired protected responses.
	if _, err := r.db.Raw().ExecContext(ctx, `DELETE FROM telegram_dispatch_turns WHERE served_at<?`, r.now().Add(-48*time.Hour).UnixMicro()); err != nil {
		return err
	}
	if r.account == "assistant" {
		//nolint:tenantsql // Bot-wide retention removes expired reply headers and their cascading parts.
		q := `DELETE FROM assistant_replies WHERE bot_id=? AND expires_at<=?`
		if r.dialect == database.DialectMySQL {
			q += " ORDER BY expires_at,tenant_id,update_id LIMIT 32"
		}
		if _, err := r.db.Raw().ExecContext(ctx, q, r.botID, r.now().UnixMilli()); err != nil {
			return err
		}
		//nolint:tenantsql // Platform maintenance removes expired scheduling metadata or expired protected responses.
		if _, err := r.db.Raw().ExecContext(ctx, `DELETE FROM assistant_request_windows WHERE bot_id=? AND minute<?`, r.botID, r.now().Unix()/60-2); err != nil {
			return err
		}
	}
	// Telegram retains updates for up to 24 h. Keep metadata-only dedup
	// receipts for another day. DB failures never acknowledge new updates.
	q := `DELETE FROM telegram_webhook_inbox WHERE created_at<?`
	if r.dialect == database.DialectMySQL {
		q += " LIMIT 5000"
	}
	if _, err := r.db.Raw().ExecContext(ctx, q, r.now().Add(-48*time.Hour).UnixMilli()); err != nil {
		return err
	}
	q = `DELETE FROM telegram_webhook_send_limits WHERE next_ms<? AND cooldown_until<?`
	if r.dialect == database.DialectMySQL {
		q += " LIMIT 1000"
	}
	cutoff := r.now().Add(-time.Hour).UnixMilli()
	if _, err := r.db.Raw().ExecContext(ctx, q, cutoff, cutoff); err != nil {
		return err
	}
	q = `DELETE FROM telegram_webhook_partitions WHERE lease_until<?`
	if r.dialect == database.DialectMySQL {
		q += " LIMIT 1000"
	}
	_, err := r.db.Raw().ExecContext(ctx, q, cutoff)
	if err != nil || r.guard == nil {
		return err
	}
	return r.pruneGuard(ctx)
}

// RetryFailed requeues only known-retryable dead letters. Administrators
// cannot automatically repeat a send with an uncertain delivery outcome.
func (r *Runtime) RetryFailed(ctx context.Context, updateID int64) (bool, error) {
	return r.retryFailed(ctx, updateID, "")
}

// RetryFailedAudited commits the authorized operator's replay and its audit
// entry together. The target is the same opaque trace used during delivery.
func (r *Runtime) RetryFailedAudited(ctx context.Context, updateID int64, actor string) (bool, error) {
	if actor == "" {
		return false, errors.New("retry audit actor required")
	}
	return r.retryFailed(ctx, updateID, actor)
}

func (r *Runtime) retryFailed(ctx context.Context, updateID int64, actor string) (bool, error) {
	tx, err := r.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := r.lockMainInboxTransport(ctx, tx); err != nil {
		if errors.Is(err, originalwebhook.ErrWebhookInactive) || errors.Is(err, originalwebhook.ErrNativeInactive) {
			return false, nil
		}
		return false, err
	}
	now := r.now()
	res, err := tx.ExecContext(ctx, `UPDATE telegram_webhook_inbox SET status='pending',attempts=0,available_at=?
		WHERE account_id=? AND bot_id=? AND update_id=? AND status='failed' AND payload<>'' AND created_at>=?
		AND (tenant_id='' OR EXISTS (SELECT 1 FROM tenants t WHERE t.id=telegram_webhook_inbox.tenant_id AND t.status='active'))`,
		now.UnixMilli(), r.account, r.botID, updateID, now.Add(-24*time.Hour).UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if actor != "" {
		if err := audit.AppendPlatformTx(ctx, tx, audit.Entry{
			Action: "telegram.webhook.retry", Actor: actor, Target: r.inboxTraceID(updateID), Success: true,
		}); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return true, nil
}

func (r *Runtime) inboxTraceID(updateID int64) string {
	return logging.QueueTraceID("telegram-inbox", r.account, strconv.FormatInt(r.botID, 10), strconv.FormatInt(updateID, 10))
}

func (r *Runtime) Counts(ctx context.Context) (map[string]int64, error) {
	rows, err := r.db.Raw().QueryContext(ctx, `SELECT status,COUNT(*) FROM telegram_webhook_inbox WHERE account_id=? AND bot_id=? GROUP BY status`, r.account, r.botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]int64)
	for rows.Next() {
		var state string
		var count int64
		if err := rows.Scan(&state, &count); err != nil {
			return nil, fmt.Errorf("read webhook queue counts: %w", err)
		}
		counts[state] = count
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if r.original != nil {
		extra, e := r.db.Raw().QueryContext(ctx, "SELECT status,COUNT(*) FROM original_main_updates WHERE tenant_id=? AND bot_id=? GROUP BY status", tenant.DefaultTenantID, r.botID)
		if e != nil {
			return nil, e
		}
		defer extra.Close()
		for extra.Next() {
			var state string
			var n int64
			if e = extra.Scan(&state, &n); e != nil {
				return nil, e
			}
			counts["original_"+state] = n
		}
		if e = extra.Err(); e != nil {
			return nil, e
		}
	}
	return counts, nil
}

func (r *Runtime) AccountID() string { return r.account }

func (r *Runtime) RecentIssues(ctx context.Context) ([]botapi.DeliveryIssue, error) {
	rows, err := r.db.Raw().QueryContext(ctx, `SELECT i.update_id,i.status,i.kind,i.attempts,i.created_at,
		i.payload<>'' AND (i.tenant_id='' OR COALESCE(t.status='active',FALSE))
		FROM telegram_webhook_inbox i LEFT JOIN tenants t ON t.id=i.tenant_id
		WHERE i.account_id=? AND i.bot_id=? AND i.status IN ('unknown','rejected','failed','invalid','expired')
		ORDER BY i.created_at DESC,i.update_id DESC LIMIT 25`, r.account, r.botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]botapi.DeliveryIssue, 0)
	cutoff := r.now().Add(-24 * time.Hour).UnixMilli()
	for rows.Next() {
		var v botapi.DeliveryIssue
		var created int64
		var available bool
		if err := rows.Scan(&v.UpdateID, &v.Status, &v.Kind, &v.Attempts, &created, &available); err != nil {
			return nil, err
		}
		v.Retryable = v.Status == "failed" && available && created >= cutoff
		v.TraceID = r.inboxTraceID(v.UpdateID)
		out = append(out, v)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if r.original != nil {
		rows, e := r.db.Raw().QueryContext(ctx, "SELECT update_id FROM original_main_updates WHERE tenant_id=? AND bot_id=? AND status='uncertain' ORDER BY created_ms DESC,update_id DESC LIMIT 25", tenant.DefaultTenantID, r.botID)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		for rows.Next() {
			v := botapi.DeliveryIssue{Kind: "original_dispatch", Status: "original_uncertain", Attempts: 1, Retryable: false}
			if e = rows.Scan(&v.UpdateID); e != nil {
				return nil, e
			}
			v.TraceID = logging.QueueTraceID("original-main-inbox", strconv.FormatInt(r.botID, 10), strconv.FormatInt(v.UpdateID, 10))
			out = append(out, v)
		}
		if e = rows.Err(); e != nil {
			return nil, e
		}
	}
	return out, nil
}
