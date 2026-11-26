package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-sql-driver/mysql"
	"github.com/go-telegram/bot/models"
)

type LegacyQADispatch func(context.Context, *models.Update) error

var ErrQATransport = errors.New("QA webhook receiver is unavailable in the current transport mode")
var ErrQAQueueBusy = errors.New("QA webhook queue is full")

// Both processes use the same bot, grants and deduplication key. Only the WebUI
// exposes Handler. Only sakura-qa binds the original Telegram update dispatcher.
func NewQAWebhookAssistant(cfg *config.Config, pdb *database.PlatformDB, d database.Dialect, api *tg.DirectBotAPI, log *slog.Logger) (*Runtime, error) {
	if !cfg.QAUsesWebhook() {
		return nil, ErrQATransport
	}
	if e := cfg.ValidateQATransport(); e != nil {
		return nil, e
	}
	keys, e := crypto.ParseKEKFromEnv(cfg.Env.Get(config.KeyMasterKEK))
	if e != nil {
		return nil, errors.New("shared QA webhook requires SAKURA_MASTER_KEK for its encrypted queue")
	}
	r, e := sharedQAAccount(cfg, pdb, d, api, log)
	if e != nil {
		return nil, e
	}
	r.qaWebhookKeys = keys
	r.secret = strings.TrimSpace(cfg.Env.Get("ASSISTANT_WEBHOOK_SECRET"))
	// Webhook activation is an explicit operator action. Neither process changes
	// Telegram's receiver while constructing the handle or consuming an update.
	r.Handler = botapi.NewWebhookHandler(func(_ context.Context, account string) (string, bool, error) {
		return r.secret, account == r.account, nil
	}, r.enqueueQAWebhook)
	return r, nil
}
func (r *Runtime) UseLegacyQA(fn LegacyQADispatch) { r.qaLegacy = fn }
func (r *Runtime) RunQAWebhook(ctx context.Context, legacyOnly bool) error {
	if r.qaWebhookKeys == nil || r.qaLegacy == nil {
		return ErrQATransport
	}
	if legacyOnly {
		r.runLegacyQA(ctx)
		return nil
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan struct{})
	// Preserve the original dispatcher ordering and its in-memory submission
	// FSM, independently of potentially long hosted model requests.
	go func() {
		defer close(finished)
		r.runLegacyQA(work)
	}()
	e := r.consumeInbox(work, false)
	cancel()
	<-finished
	return e
}

func (r *Runtime) runLegacyQA(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		worked, e := r.processOne(ctx, " AND i.kind='qa_legacy'")
		wait := time.Second
		if e == nil && worked {
			wait = time.Millisecond
		} else if e != nil && ctx.Err() == nil {
			r.logger.Warn("原 QA Webhook 消费暂缓")
		}
		timer.Reset(wait)
	}
}

// RunSharedHostedQA can run on multiple platform workers. The original QA
// handler and its legacy state never attach to these workers.
func (r *Runtime) RunSharedHostedQA(ctx context.Context) error {
	if r.qaWebhookKeys == nil {
		return ErrQATransport
	}
	return r.consumeInbox(ctx, false)
}

// RegisterSharedQA is an explicit, fenced operation on the existing Bot.
// A first switch must not replay an unacknowledged legacy polling backlog.
func (r *Runtime) RegisterSharedQA(ctx context.Context, endpoint string, updateTypes []string) error {
	if r.qaWebhookKeys == nil || endpoint == "" || len(updateTypes) == 0 {
		return ErrQATransport
	}
	tx, err := r.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = r.lockQAReceiver(ctx, tx); err != nil {
		return err
	}
	var running bool
	if err = tx.QueryRowContext(ctx, `SELECT IS_USED_LOCK(CONCAT('qa_runtime:',DATABASE())) IS NOT NULL`).Scan(&running); err != nil {
		return err
	}
	if !running {
		return errors.New("the existing QA process must be ready before registering its receiver")
	}
	var current struct {
		URL     string `json:"url"`
		Pending int64  `json:"pending_update_count"`
	}
	if err = r.api.CallMethod(ctx, r.token, "getWebhookInfo", nil, &current); err != nil {
		return errors.New("could not verify original QA transport with Telegram")
	}
	if current.URL != "" && current.URL != endpoint {
		return errors.New("the QA Bot is already registered at a different endpoint")
	}
	if current.URL == "" && current.Pending > 0 {
		return fmt.Errorf("the QA Bot has %d outstanding polling updates", current.Pending)
	}
	var registered bool
	if err = r.api.CallMethod(ctx, r.token, "setWebhook", map[string]any{
		"url": endpoint, "secret_token": r.secret, "allowed_updates": updateTypes,
		"drop_pending_updates": false, "max_connections": 1,
	}, &registered); err != nil || !registered {
		return errors.New("Telegram did not confirm QA Webhook registration")
	}
	return tx.Commit()
}
func qaScope(bot, update int64) crypto.AADScope {
	return crypto.AADScope{TenantID: tenant.DefaultTenantID, ResourceType: "qa_webhook", ResourceID: fmt.Sprintf("%d/%d", bot, update)}
}

// The holder of the original QA singleton lease selects its operating mode.
// A stale WebUI will answer 503 after the consumer has switched to polling.
func SelectQATransport(ctx context.Context, pdb *database.PlatformDB, botID int64, webhook bool) error {
	mode := "polling"
	if webhook {
		mode = "webhook"
	}
	if botID <= 0 {
		return ErrQATransport
	}
	tx, e := pdb.Raw().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback()
	_, e = tx.ExecContext(ctx, `INSERT INTO telegram_qa_transports(bot_id,mode,updated_at) VALUES(?,?,?) ON DUPLICATE KEY UPDATE bot_id=bot_id`, botID, mode, time.Now().UnixMilli())
	if e != nil {
		return e
	}
	var previous string
	if e = tx.QueryRowContext(ctx, `SELECT mode FROM telegram_qa_transports WHERE bot_id=? FOR UPDATE`, botID).Scan(&previous); e != nil {
		return e
	}
	if previous == "webhook" && !webhook {
		var pending bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM telegram_webhook_inbox WHERE account_id='assistant' AND bot_id=? AND status IN ('pending','working','sending','failed') AND created_at>=?)`, botID, time.Now().Add(-24*time.Hour).UnixMilli()).Scan(&pending); e != nil {
			return e
		}
		if pending {
			return errors.New("QA webhook queue still has unfinished updates; drain it before switching to polling")
		}
	}
	if _, e = tx.ExecContext(ctx, `UPDATE telegram_qa_transports SET mode=?,updated_at=? WHERE bot_id=?`, mode, time.Now().UnixMilli(), botID); e != nil {
		return e
	}
	return tx.Commit()
}
func (r *Runtime) checkQAReceiver(ctx context.Context) error {
	var mode string
	e := r.db.Raw().QueryRowContext(ctx, `SELECT mode FROM telegram_qa_transports WHERE bot_id=?`, r.botID).Scan(&mode)
	if errors.Is(e, sql.ErrNoRows) {
		// A new WebUI can buffer before the first worker starts. A pre-V42
		// polling process can hold qa_runtime without recording any mode.
		_, e = r.db.Raw().ExecContext(ctx, `INSERT INTO telegram_qa_transports(bot_id,mode,updated_at) SELECT ?,'webhook',? WHERE IS_USED_LOCK(CONCAT('qa_runtime:',DATABASE())) IS NULL ON DUPLICATE KEY UPDATE bot_id=telegram_qa_transports.bot_id`, r.botID, r.now().UnixMilli())
		if e != nil {
			return e
		}
		e = r.db.Raw().QueryRowContext(ctx, `SELECT mode FROM telegram_qa_transports WHERE bot_id=?`, r.botID).Scan(&mode)
	}
	if errors.Is(e, sql.ErrNoRows) {
		return ErrQATransport
	}
	if e != nil {
		return e
	}
	if mode != "webhook" {
		return ErrQATransport
	}
	return nil
}
func (r *Runtime) lockQAReceiver(ctx context.Context, tx *sql.Tx) error {
	var mode string
	if e := tx.QueryRowContext(ctx, `SELECT mode FROM telegram_qa_transports WHERE bot_id=? FOR UPDATE`, r.botID).Scan(&mode); e != nil {
		return e
	}
	if mode != "webhook" {
		return ErrQATransport
	}
	return nil
}
func (r *Runtime) enqueueQAWebhook(ctx context.Context, account string, id int64, raw json.RawMessage) error {
	if r.qaWebhookKeys == nil || account != r.account {
		return ErrQATransport
	}
	if e := r.checkQAReceiver(ctx); e != nil {
		return e
	}
	handled, e := r.RoutePollingAssistant(ctx, raw)
	if e != nil {
		return e
	}
	if handled {
		// Admission may have found a suspended tenant and produced no job.
		// Always retain a metadata-only receipt before acknowledging the update.
		return r.enqueueTask(ctx, account, id, "", "", task{})
	}
	chat, user, e := pollingSource(raw)
	if e != nil {
		return botapi.ErrInvalidUpdate
	}
	// Legacy can handle only default/unbound events. Never copy full tenant
	// updates into this payload: their branch above uses the existing typed task.
	var parsed models.Update
	if e = json.Unmarshal(raw, &parsed); e != nil || parsed.ID != id {
		return botapi.ErrInvalidUpdate
	}
	enc, e := r.qaWebhookKeys.Encrypt(raw, qaScope(r.botID, id))
	if e != nil {
		return e
	}
	if chat == 0 {
		chat = user
	}
	partition := "qa:" + strconv.FormatInt(chat, 10)
	data, e := json.Marshal(task{QAUpdate: enc, ChatID: chat, User: user})
	if e != nil {
		return e
	}
	tx, e := r.db.Raw().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = r.lockQAReceiver(ctx, tx); e != nil {
		return e
	}
	var exists bool
	if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM telegram_webhook_inbox WHERE account_id=? AND bot_id=? AND update_id=?)`, r.account, r.botID, id).Scan(&exists); e != nil || exists {
		return e
	}
	var total, local int
	if e = tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(partition_key=?),0) FROM telegram_webhook_inbox WHERE account_id=? AND bot_id=? AND tenant_id=? AND kind='qa_legacy' AND status IN ('pending','working','sending')`, partition, r.account, r.botID, tenant.DefaultTenantID).Scan(&total, &local); e != nil {
		return e
	}
	if total >= 1024 || local >= 64 {
		return ErrQAQueueBusy
	}
	now := r.now().UnixMilli()
	_, e = tx.ExecContext(ctx, `INSERT INTO telegram_webhook_inbox(account_id,bot_id,update_id,tenant_id,partition_key,kind,payload,status,available_at,created_at)
 VALUES(?,?,?,?,?,'qa_legacy',?,'pending',?,?) ON DUPLICATE KEY UPDATE update_id=update_id`, r.account, r.botID, id, tenant.DefaultTenantID, partition, string(data), now, now)
	if e != nil {
		return e
	}
	return tx.Commit()
}

func (r *Runtime) dispatchLegacyQA(ctx context.Context, e entry) error {
	if r.qaLegacy == nil || r.qaWebhookKeys == nil {
		return r.deferEntry(ctx, e, time.Second, false)
	}
	if e.tenant != tenant.DefaultTenantID || e.body.QAUpdate == nil {
		return r.finish(ctx, e, "invalid")
	}
	plain, err := r.qaWebhookKeys.Decrypt(e.body.QAUpdate, qaScope(r.botID, e.id))
	if err != nil {
		return r.retry(ctx, e)
	}
	var u update
	var upd models.Update
	if json.Unmarshal(plain, &u) != nil || u.ID != e.id || json.Unmarshal(plain, &upd) != nil {
		return r.finish(ctx, e, "invalid")
	}
	handled, err := r.routeSharedQA(ctx, plain, u, func(string, string, task) error { return nil })
	if err != nil {
		return r.retry(ctx, e)
	}
	if handled {
		return r.finish(ctx, e, "expired")
	}
	// Old handlers may send Telegram messages, write submissions or start a
	// paid job. No automatic retry is safe after crossing this dispatch fence.
	res, err := r.db.Raw().ExecContext(ctx, `UPDATE telegram_webhook_inbox SET status='sending',payload='',available_at=? WHERE account_id=? AND bot_id=? AND tenant_id=? AND update_id=? AND status='working' AND lease_id=?`, r.now().Add(time.Minute).UnixMilli(), r.account, r.botID, e.tenant, e.id, e.lease)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return e
	}
	work := tenant.WithContext(ctx, tenant.DefaultSelfHostedContext("bot:qa", ""))
	state := "done"
	if r.qaLegacy(work, &upd) != nil {
		state = "unknown"
	}
	save, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	return r.finish(save, e, state)
}

// WaitQASend coordinates legacy SDK sends with the same bot's hosted replies.
func (r *Runtime) WaitQASend(ctx context.Context, chat int64) error {
	for {
		delay, e := r.reserveSend(ctx, tenant.DefaultTenantID, chat, ratelimit.PriorityInteractive, 1)
		if e != nil || delay <= 0 {
			return e
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}
func (r *Runtime) RecordQAFlood(ctx context.Context, chat int64, wait time.Duration) error {
	return r.floodWait(ctx, chat, wait)
}

func QAModeTableMissing(e error) bool {
	var me *mysql.MySQLError
	return errors.As(e, &me) && me.Number == 1146
}
