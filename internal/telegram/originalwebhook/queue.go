// Package originalwebhook bridges the hosted receiver and the original Bot's dispatcher.
package originalwebhook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type Policy struct {
	// Unbound may reserve a possible original discussion during Capture.
	// The true argument requires proof before any original handler runs.
	Unbound func(context.Context, mtproto.WebhookEvent, bool) (bool, error)
	Admin   func(int64) bool
	Guard   func(int64) bool
}

const (
	shareLock    = " FOR SHARE"
	tryShareLock = " FOR SHARE NOWAIT"
)

func foreignForward(ctx context.Context, tx *sql.Tx, ev mtproto.WebhookEvent, lock string) (bool, error) {
	if ev.Message == nil || ev.Message.FwdFrom == nil || ev.Message.FwdFrom.FromID >= 0 {
		return false, nil
	}
	var tid string
	e := tx.QueryRowContext(ctx, "SELECT tenant_id FROM managed_chats WHERE telegram_chat_id=?"+lock, ev.Message.FwdFrom.FromID).Scan(&tid)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	return tid != tenant.DefaultTenantID, e
}

type Queue struct {
	db   *sql.DB
	bot  int64
	gate Policy
	keys *crypto.KeyRing
}

// A transport-only caller can omit keys. Receiving a body always requires a key ring.
func New(db *database.PlatformDB, bot int64, keys *crypto.KeyRing, gate Policy) *Queue {
	return &Queue{db: db.Raw(), bot: bot, gate: gate, keys: keys}
}

type Pin struct {
	Chat                     int64
	Tenant, Community, Asset string
	OldGuard                 bool
	RejectHosted             bool
}

// An unscoped group receipt keeps only the peer category needed to reject a
// replay. It never keeps the Telegram chat ID, including during erasure.
const ignoredGroupPeer = -1

func (q *Queue) scope(ctx context.Context, tx *sql.Tx, e mtproto.WebhookEvent, verifyUnbound bool, lock string) (Pin, bool, error) {
	p := Pin{Chat: e.ChatID}
	if p.Chat == 0 {
		return p, false, nil
	}
	if p.Chat > 0 {
		if e.Actor != p.Chat || e.Kind == "" {
			return p, false, nil
		}
		if q.gate.Admin == nil || !q.gate.Admin(e.Actor) {
			var linked, original, foreign int
			err := tx.QueryRowContext(ctx, `SELECT COUNT(DISTINCT i.user_id),COALESCE(MAX(t.id=? AND u.status='active' AND m.status='active' AND t.status='active'),0),COALESCE(MAX(t.id<>? AND m.status='active'),0)
 FROM user_identities i JOIN platform_users u ON u.id=i.user_id LEFT JOIN tenant_members m ON m.user_id=u.id LEFT JOIN tenants t ON t.id=m.tenant_id
 WHERE i.provider='telegram_oidc' AND i.subject=?`, tenant.DefaultTenantID, tenant.DefaultTenantID, strconv.FormatInt(e.Actor, 10)).Scan(&linked, &original, &foreign)
			if err != nil {
				return p, false, err
			}
			if linked > 0 && (original == 0 || foreign != 0) {
				return p, false, nil
			}
			// Unlinked private users retain the original public Bot commands. Private
			// bindings, approval tokens and custom Bot traffic are never passed here.
		}
		p.Tenant, p.Community = tenant.DefaultTenantID, tenant.DefaultCommunityID
		return p, true, nil
	}
	var enabled, active bool
	var since int64
	err := tx.QueryRowContext(ctx, `SELECT m.tenant_id,m.community_id,m.id,m.enabled,t.status='active',FLOOR(UNIX_TIMESTAMP(m.created_at))
 FROM managed_chats m JOIN tenants t ON t.id=m.tenant_id WHERE m.telegram_chat_id=?`+lock, p.Chat).Scan(&p.Tenant, &p.Community, &p.Asset, &enabled, &active, &since)
	if err == nil {
		if !enabled || !active || e.Occurred != 0 && e.Occurred < since {
			p.Tenant, p.Community, p.Asset = "", "", ""
			return p, false, nil
		}
		allowed := p.Tenant == tenant.DefaultTenantID
		if allowed && q.gate.Guard != nil {
			p.OldGuard = q.gate.Guard(p.Chat)
		}
		return p, allowed, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return p, false, err
	}
	if q.gate.Unbound == nil || e.Kind == "" {
		return p, false, nil
	}
	allowed, err := q.gate.Unbound(ctx, e, verifyUnbound)
	if allowed && err == nil {
		p.Tenant, p.Community = tenant.DefaultTenantID, tenant.DefaultCommunityID
		if q.gate.Guard != nil {
			p.OldGuard = q.gate.Guard(p.Chat)
		}
	}
	return p, allowed, err
}
func readPin(ctx context.Context, tx *sql.Tx, bot, update, receivedChat int64) (Pin, error) {
	var p Pin
	e := tx.QueryRowContext(ctx, "SELECT chat_id,COALESCE(tenant_id,''),community_id,asset_id,old_guard FROM original_main_updates WHERE bot_id=? AND update_id=?", bot, update).Scan(&p.Chat, &p.Tenant, &p.Community, &p.Asset, &p.OldGuard)
	p.RejectHosted = (p.Chat < 0 || receivedChat < 0) && (p.Chat != receivedChat || p.Tenant == "")
	return p, e
}

// Capture persists the first binding and only the allowed original event body
// before Telegram is acknowledged. Both consumers reuse the original binding.
func (q *Queue) Capture(ctx context.Context, id int64, raw []byte) (Pin, error) {
	event, e := mtproto.ParseWebhookEvent(raw, q.bot)
	if e != nil {
		return Pin{}, e
	}
	tx, e := q.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if e != nil {
		return Pin{}, e
	}
	defer tx.Rollback()
	var mode string
	e = tx.QueryRowContext(ctx, "SELECT mode FROM main_bot_transport WHERE bot_id=? FOR SHARE", q.bot).Scan(&mode)
	if e != nil || mode != "webhook" {
		return Pin{}, errors.New("original Webhook cutover is not active")
	}
	// The first binding is immutable. A retry can acknowledge an existing
	// receipt even while a worker is verifying the original conversation.
	pinned, e := readPin(ctx, tx, q.bot, id, event.ChatID)
	if e == nil {
		return pinned, tx.Commit()
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return Pin{}, e
	}
	// An in-flight Guard action may hold the group lock across an RPC. Leave
	// the update unacknowledged so Telegram can retry it without occupying a
	// pooled connection while unrelated chats are being received.
	p, allow, e := q.scope(ctx, tx, event, false, tryShareLock)
	if e != nil {
		return Pin{}, e
	}
	if allow {
		foreign, e := foreignForward(ctx, tx, event, tryShareLock)
		if e != nil {
			return Pin{}, e
		}
		allow = !foreign
	}
	var body []byte
	state := "ignored"
	if allow && event.Kind != "" {
		body, e = q.protectPayload(p, id, event)
		if e != nil {
			return Pin{}, e
		}
		state = "pending"
	}
	if p.Tenant == "" {
		p.Chat = 0
		if event.ChatID < 0 {
			p.Chat = ignoredGroupPeer
		}
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO original_main_updates(bot_id,update_id,chat_id,tenant_id,community_id,asset_id,old_guard,status,body,created_ms)
 VALUES(?,?,?,NULLIF(?,''),?,?,?,?,?,?) ON DUPLICATE KEY UPDATE update_id=update_id`, q.bot, id, p.Chat, p.Tenant, p.Community, p.Asset, p.OldGuard, state, body, time.Now().UnixMilli())
	if e != nil {
		return Pin{}, e
	}
	p, e = readPin(ctx, tx, q.bot, id, event.ChatID)
	if e != nil {
		return Pin{}, e
	}
	return p, tx.Commit()
}

type Deliver func(context.Context, mtproto.WebhookEvent) error

// A join or departure may arrive as a service message and as chat_member.
// Each transport has its own ordinal for distinct transitions in one second.
func (q *Queue) members(ctx context.Context, tx *sql.Tx, p Pin, id int64, ev *mtproto.WebhookEvent) (bool, error) {
	kept := ev.Participants[:0]
	for _, v := range ev.Participants {
		if v.WasPresent == v.IsPresent {
			kept = append(kept, v)
			continue
		}
		h := sha256.Sum256([]byte(fmt.Sprintf("%d/%d/%d/%t", p.Chat, v.UserID, v.Date.Unix(), v.IsPresent)))
		receipt := id
		if ev.MemberStream == "service" {
			receipt = ev.ServiceID
		}
		args := []any{q.bot, p.Tenant, p.Asset, h[:]}
		var exists, n, maximum int64
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(stream=? AND delivery=?),0),COALESCE(MAX(CASE WHEN stream=? THEN ordinal ELSE 0 END),0),COALESCE(MAX(ordinal),0)
 FROM original_main_members WHERE bot_id=? AND tenant_id=? AND asset_id=? AND fact=?`, append([]any{ev.MemberStream, receipt, ev.MemberStream}, args...)...).Scan(&exists, &n, &maximum)
		if err != nil {
			return false, err
		}
		if exists > 0 {
			continue
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO original_main_members(bot_id,tenant_id,asset_id,fact,stream,delivery,ordinal,seen_ms) VALUES(?,?,?,?,?,?,?,?)", append(args, ev.MemberStream, receipt, n+1, time.Now().UnixMilli())...)
		if err != nil {
			return false, err
		}
		if n+1 > maximum {
			kept = append(kept, v)
		}
	}
	ev.Participants = kept
	return len(kept) > 0, nil
}

func (q *Queue) checkpoint(ctx context.Context, tx *sql.Tx, p Pin, id int64, ev mtproto.WebhookEvent) (bool, error) {
	var key string
	var version any
	switch {
	case ev.Message != nil:
		key = fmt.Sprintf("m/%d/%d", p.Chat, ev.Message.ID)
		kind := ""
		if ev.Message.Media != nil {
			kind = ev.Message.Media.Kind
		}
		// File IDs, access hashes and identity formatting differ by protocol.
		version = struct {
			Text, Media string
		}{ev.Message.Text, kind}
	case ev.Callback != nil:
		key = "c/" + ev.CallbackID
	case ev.JoinRequest != nil:
		key = fmt.Sprintf("j/%d/%d/%d", p.Chat, ev.JoinRequest.UserID, ev.Occurred)
	default:
		return true, nil
	}
	encoded := sha256.Sum256([]byte(key))
	body, err := json.Marshal(version)
	if err != nil {
		return false, err
	}
	hash := sha256.Sum256(body)
	var lastTime, update int64
	var oldEdit bool
	var prev []byte
	args := []any{q.bot, p.Tenant, p.Asset, encoded[:]}
	e := tx.QueryRowContext(ctx, "SELECT source_time,edited,update_id,body_hash FROM original_main_checkpoints WHERE bot_id=? AND tenant_id=? AND asset_id=? AND event_key=? FOR UPDATE", args...).Scan(&lastTime, &oldEdit, &update, &prev)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return false, e
	}
	edit := ev.Kind == "edit"
	if e == nil && (!edit || ev.Occurred < lastTime || ev.Occurred == lastTime && oldEdit &&
		(bytes.Equal(prev, hash[:]) || id > 0 && update > 0 && id <= update)) {
		return false, nil
	}
	args = append(args, ev.Occurred, edit, id, hash[:], time.Now().UnixMilli())
	_, e = tx.ExecContext(ctx, `INSERT INTO original_main_checkpoints(bot_id,tenant_id,asset_id,event_key,source_time,edited,update_id,body_hash,seen_ms)
 VALUES(?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE source_time=VALUES(source_time),edited=VALUES(edited),update_id=VALUES(update_id),body_hash=VALUES(body_hash),seen_ms=VALUES(seen_ms)`, args...)
	return e == nil, e
}

// ProcessOne never repeats arbitrary old handlers after a lost acknowledgment.
// A crash before dispatch retains pending. A crash during a side effect leaves
// an uncertain receipt; operators can reconcile it without resending it.
func (q *Queue) ProcessOne(ctx context.Context, deliver Deliver) (bool, error) {
	return q.processOne(ctx, deliver, nil)
}

func (q *Queue) processOne(ctx context.Context, deliver Deliver, log *slog.Logger) (worked bool, err error) {
	ctx = logging.WithOperation(ctx, "", "main")
	defer func() {
		if log != nil && err != nil && ctx.Err() == nil {
			log.WarnContext(ctx, "旧 Bot 兼容事件处理暂缓", "error_type", fmt.Sprintf("%T", err))
		}
	}()
	tx, e := q.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if e != nil {
		return false, e
	}
	defer tx.Rollback()
	var id, at int64
	var p Pin
	var body []byte
	now := time.Now()
	e = tx.QueryRowContext(ctx, `SELECT x.update_id,x.chat_id,x.tenant_id,x.community_id,x.asset_id,x.body,x.created_ms FROM original_main_updates x
 WHERE x.bot_id=? AND x.tenant_id=? AND x.status='pending' AND x.lease_ms<=?
 AND NOT EXISTS(SELECT 1 FROM original_main_updates y WHERE y.bot_id=x.bot_id AND y.chat_id=x.chat_id AND y.update_id<x.update_id AND y.status IN ('pending','dispatching'))
 ORDER BY x.created_ms,x.update_id LIMIT 1 FOR UPDATE SKIP LOCKED`, q.bot, tenant.DefaultTenantID, now.UnixMilli()).Scan(&id, &p.Chat, &p.Tenant, &p.Community, &p.Asset, &body, &at)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	ctx = logging.WithOperation(ctx, logging.QueueTraceID("original-main-inbox",
		strconv.FormatInt(q.bot, 10), strconv.FormatInt(id, 10)), "main")
	ctx = logging.WithSubject(ctx, p.Tenant, p.Community, "")
	if now.Sub(time.UnixMilli(at)) > telegramRetention {
		return q.discardPending(ctx, tx, p, id)
	}
	ev, e := q.openPayload(p, id, body)
	if e != nil {
		return q.delayPending(ctx, tx, p, id, e)
	}
	ctx = logging.WithSubject(ctx, p.Tenant, p.Community, "tg:"+strconv.FormatInt(ev.Actor, 10))
	current, allow, e := q.scope(ctx, tx, ev, true, shareLock)
	if e != nil {
		return q.delayPending(ctx, tx, p, id, e)
	}
	if allow {
		foreign, e := foreignForward(ctx, tx, ev, shareLock)
		if e != nil {
			return false, e
		}
		allow = !foreign
	}
	allow = allow && current.Tenant == p.Tenant && current.Asset == p.Asset && current.Community == p.Community && time.Since(time.UnixMilli(at)) <= telegramRetention
	if allow && ev.Kind == "participants" {
		allow, e = q.members(ctx, tx, p, id, &ev)
		if e != nil {
			return false, e
		}
	}
	if allow {
		allow, e = q.checkpoint(ctx, tx, p, id, ev)
		if e != nil {
			return false, e
		}
	}
	if !allow {
		return q.discardPending(ctx, tx, p, id)
	}
	claim := database.NewUUIDv7Hex()
	_, e = tx.ExecContext(ctx, "UPDATE original_main_updates SET status='dispatching',claim=?,lease_ms=? WHERE tenant_id=? AND bot_id=? AND update_id=?", claim, time.Now().Add(2*time.Minute).UnixMilli(), p.Tenant, q.bot, id)
	if e != nil {
		return false, e
	}
	if e = tx.Commit(); e != nil {
		return false, e
	}
	work, cancel := context.WithCancel(tenant.WithContext(ctx, tenant.Context{TenantID: p.Tenant, CommunityID: p.Community, ActorID: "tg:" + strconv.FormatInt(ev.Actor, 10)}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-t.C:
				r, e := q.db.ExecContext(work, "UPDATE original_main_updates SET lease_ms=? WHERE tenant_id=? AND bot_id=? AND update_id=? AND claim=? AND status='dispatching'", time.Now().Add(2*time.Minute).UnixMilli(), p.Tenant, q.bot, id, claim)
				if e != nil {
					cancel()
					return
				}
				n, e := r.RowsAffected()
				if e != nil || n != 1 {
					cancel()
					return
				}
			}
		}
	}()
	result := func() (err error) {
		defer func() {
			if recover() != nil {
				err = errors.New("original handler failed")
			}
		}()
		return deliver(work, ev)
	}()
	cancel()
	<-done
	state := "delivered"
	if result != nil || ctx.Err() != nil {
		state = "uncertain"
	}
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	_, e = q.db.ExecContext(finish, "UPDATE original_main_updates SET status=?,body=NULL,claim='',lease_ms=0 WHERE tenant_id=? AND bot_id=? AND update_id=? AND claim=? AND status='dispatching'", state, p.Tenant, q.bot, id, claim)
	return true, e
}

func (q *Queue) discardPending(ctx context.Context, tx *sql.Tx, p Pin, id int64) (bool, error) {
	if _, e := tx.ExecContext(ctx, "UPDATE original_main_updates SET status='discarded',body=NULL,lease_ms=0 WHERE tenant_id=? AND bot_id=? AND update_id=?", p.Tenant, q.bot, id); e != nil {
		return false, e
	}
	return true, tx.Commit()
}

// Back off before another attempt on this chat. An inaccessible key or
// unresolved discussion must not prevent unrelated chats from proceeding.
func (q *Queue) delayPending(ctx context.Context, tx *sql.Tx, p Pin, id int64, cause error) (bool, error) {
	if _, err := tx.ExecContext(ctx, "UPDATE original_main_updates SET lease_ms=? WHERE tenant_id=? AND bot_id=? AND update_id=?",
		time.Now().Add(time.Minute).UnixMilli(), p.Tenant, q.bot, id); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, cause
}

func (q *Queue) Run(ctx context.Context, deliver Deliver, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	var next time.Time
	for ctx.Err() == nil {
		if !time.Now().Before(next) {
			_, _ = q.db.ExecContext(ctx, "DELETE FROM original_main_members WHERE tenant_id=? AND bot_id=? AND seen_ms<? LIMIT 2000", tenant.DefaultTenantID, q.bot, time.Now().Add(-30*24*time.Hour).UnixMilli())
			_, _ = q.db.ExecContext(ctx, "DELETE FROM original_main_checkpoints WHERE tenant_id=? AND bot_id=? AND seen_ms<? LIMIT 2000", tenant.DefaultTenantID, q.bot, time.Now().Add(-30*24*time.Hour).UnixMilli())
			_, e := q.db.ExecContext(ctx, "UPDATE original_main_updates SET status='uncertain',body=NULL,claim='',lease_ms=0 WHERE tenant_id=? AND bot_id=? AND status='dispatching' AND lease_ms<?", tenant.DefaultTenantID, q.bot, time.Now().UnixMilli())
			if e != nil && ctx.Err() == nil {
				log.Warn("旧 Bot 回执恢复暂缓")
			}
			//nolint:tenantsql // Bot-wide dedup retention never selects tenant messages.
			_, _ = q.db.ExecContext(ctx, "DELETE FROM original_main_updates WHERE bot_id=? AND status IN ('delivered','discarded','ignored','uncertain') AND created_ms<? LIMIT 2000", q.bot, time.Now().Add(-30*24*time.Hour).UnixMilli())
			next = time.Now().Add(time.Minute)
		}
		worked, e := q.processOne(ctx, deliver, log)
		if worked && e == nil {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	return nil
}

// ActivateNative returns the transport fence to the holder of the original
// MTProto session after the upstream Webhook is removed and its queue drained.
func (q *Queue) ActivateNative(ctx context.Context, check func(context.Context) error) error {
	tx, e := q.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback()
	_, e = tx.ExecContext(ctx, "INSERT INTO main_bot_transport(bot_id,mode,changed_ms) VALUES(?,'mtproto',?) ON DUPLICATE KEY UPDATE bot_id=bot_id", q.bot, time.Now().UnixMilli())
	if e != nil {
		return e
	}
	var old string
	e = tx.QueryRowContext(ctx, "SELECT mode FROM main_bot_transport WHERE bot_id=? FOR UPDATE", q.bot).Scan(&old)
	if e != nil {
		return e
	}
	if old == "webhook" || check != nil {
		if check == nil {
			return errors.New("verify remote Webhook removal before enabling MTProto updates")
		}
		if e = check(ctx); e != nil {
			return e
		}
		var pending int
		if e = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM original_main_updates WHERE tenant_id=? AND bot_id=? AND status IN ('pending','dispatching')", tenant.DefaultTenantID, q.bot).Scan(&pending); e != nil {
			return e
		}
		if pending > 0 {
			return errors.New("drain pending original Webhook deliveries before enabling MTProto updates")
		}
	}
	if old == "webhook" {
		if e = q.requireHostedInboxDrained(ctx, tx, "main"); e != nil {
			return e
		}
	}
	_, e = tx.ExecContext(ctx, "UPDATE main_bot_transport SET mode='mtproto',changed_ms=? WHERE bot_id=?", time.Now().UnixMilli(), q.bot)
	if e != nil {
		return e
	}
	return tx.Commit()
}
func (q *Queue) Register(ctx context.Context, send func(context.Context) error) error {
	tx, e := q.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var mode string
	e = tx.QueryRowContext(ctx, "SELECT mode FROM main_bot_transport WHERE bot_id=? FOR UPDATE", q.bot).Scan(&mode)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if mode != "webhook" {
		return ErrWebhookInactive
	}
	if e = send(ctx); e != nil {
		return e
	}
	return tx.Commit()
}
