package botingress

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/botcmd"
	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/runtimeconfig"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/sessions"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type commandRecorder struct {
	mtproto.Messenger
	sends   int
	reply   string
	options mtproto.SendOptions
}

func (f *commandRecorder) SendMessage(_ context.Context, _ any, s string, opts mtproto.SendOptions) (int, error) {
	f.sends++
	f.reply = s
	f.options = opts
	return 100 + f.sends, nil
}
func (f *commandRecorder) AnswerCallback(context.Context, int64, string, bool) error { return nil }
func (f *commandRecorder) SelfID() int64                                             { return 139 }
func (f *commandRecorder) BotID() int64                                              { return 139 }
func (f *commandRecorder) IsConnected() bool                                         { return true }

func TestMySQLOriginalWebhookBridge(t *testing.T) { withMySQLIngress(t, testOriginalBridge) }

type registrationEvents chan struct{}

func (w registrationEvents) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("Telegram Webhook 已注册")) {
		select {
		case w <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func TestMySQLOriginalWebhookRegistersAfterCutover(t *testing.T) {
	withMySQLIngress(t, func(t *testing.T, db *sql.DB, d database.Dialect) {
		const endpoint = "https://console.example/webhooks/telegram/bot/main"
		registered := make(registrationEvents, 1)
		var providerCalls atomic.Int32
		remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			providerCalls.Add(1)
			var request struct {
				URL                string `json:"url"`
				DropPendingUpdates *bool  `json:"drop_pending_updates"`
			}
			if r.URL.Path != "/bot139:synthetic/setWebhook" || json.NewDecoder(r.Body).Decode(&request) != nil ||
				request.URL != endpoint || request.DropPendingUpdates == nil || *request.DropPendingUpdates {
				t.Error("unexpected webhook registration")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		}))
		defer remote.Close()
		tmp := t.TempDir()
		env := filepath.Join(tmp, ".env")
		settings := "SAKURA_DEPLOY_MODE=saas\nSAKURA_MAIN_TRANSPORT=webhook\n" +
			"TELEGRAM_BOT_TOKEN=139:synthetic\nTELEGRAM_WEBHOOK_SECRET=synthetic-secret\n" +
			"TELEGRAM_WEBHOOK_PUBLIC_URL=" + endpoint + "\n"
		if err := os.WriteFile(env, []byte(settings), 0600); err != nil {
			t.Fatal(err)
		}
		pdb := database.NewPlatformDB(db)
		q := originalwebhook.New(pdb, 139, nil, originalwebhook.Policy{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if err := q.ActivateNative(ctx, nil); err != nil {
			t.Fatal(err)
		}
		rt, err := NewMain(config.New(env, filepath.Join(tmp, "config.json")), pdb, d,
			tg.NewDirectBotAPI(tg.WithDirectBaseURL(remote.URL)), slog.New(slog.NewTextHandler(registered, nil)))
		if err != nil {
			t.Fatal(err)
		}
		rt.UseOriginalQueue(q)
		firstAttemptFinished := make(chan struct{})
		resume := make(chan struct{})
		var clockReads atomic.Int32
		rt.now = func() time.Time {
			if clockReads.Add(1) == 2 {
				// The first cleanup starts after the initial registration attempt.
				close(firstAttemptFinished)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			}
			return time.Now()
		}
		done := make(chan error, 1)
		go func() { done <- rt.Run(ctx) }()
		defer func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		select {
		case <-firstAttemptFinished:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not reach the first registration attempt")
		}
		if providerCalls.Load() != 0 {
			t.Fatal("registered before the original receiver activated Webhook mode")
		}
		if err := q.ActivateWebhook(ctx, endpoint, func(context.Context) (originalwebhook.RemoteReceiver, error) {
			return originalwebhook.RemoteReceiver{}, nil
		}); err != nil {
			t.Fatal(err)
		}
		close(resume)
		select {
		case <-registered:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not promptly register after the cutover")
		}
		if providerCalls.Load() != 1 {
			t.Fatal("expected one provider registration after cutover")
		}
	})
}

func testOriginalBridge(t *testing.T, db *sql.DB, d database.Dialect) {
	ctx := t.Context()
	const botID = int64(139)
	const dc = int64(-1000000000138)
	const fc = int64(-1000000000139)
	var registers, answers atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot139:synthetic/setWebhook":
			var b struct {
				Allowed []string `json:"allowed_updates"`
				Drop    bool     `json:"drop_pending_updates"`
				Secret  string   `json:"secret_token"`
			}
			if e := json.NewDecoder(r.Body).Decode(&b); e != nil || b.Drop || b.Secret != "synthetic-secret" || !strings.Contains(strings.Join(b.Allowed, ","), "chat_join_request") {
				t.Fatal("unexpected webhook parameters")
			}
			registers.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/bot139:synthetic/answerCallbackQuery":
			var b struct {
				ID string `json:"callback_query_id"`
			}
			if json.NewDecoder(r.Body).Decode(&b) != nil || b.ID != "opaque-fixture-callback" {
				t.Error("callback id changed")
			}
			answers.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/bot139:synthetic/sendMessage":
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":123}}`)
		default:
			t.Error("unexpected fake Telegram call", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer remote.Close()
	tmp := t.TempDir()
	env := filepath.Join(tmp, ".env")
	if e := os.WriteFile(env, []byte("SAKURA_DEPLOY_MODE=saas\nSAKURA_MAIN_TRANSPORT=webhook\nTELEGRAM_BOT_TOKEN=139:synthetic\nTELEGRAM_WEBHOOK_SECRET=synthetic-secret\nTELEGRAM_WEBHOOK_PUBLIC_URL=https://console.example/webhooks/telegram/bot/main\nREPORT_ADMIN_IDS=50\n"), 0600); e != nil {
		t.Fatal(e)
	}
	cfg := config.New(env, filepath.Join(tmp, "config.json"))
	pdb := database.NewPlatformDB(db)
	api := tg.NewDirectBotAPI(tg.WithDirectBaseURL(remote.URL))
	rt, e := NewMain(cfg, pdb, d, api, nil)
	if e != nil {
		t.Fatal(e)
	}
	queueKeys, e := crypto.NewKeyRing("queue-v1", map[string][32]byte{"queue-v1": {5}})
	if e != nil {
		t.Fatal(e)
	}
	q := originalwebhook.New(pdb, botID, queueKeys, originalwebhook.Policy{})
	rt.UseOriginalQueue(q)
	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/telegram/bot/{account_id}", rt.Handler)
	send := func(raw string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/webhooks/telegram/bot/main", strings.NewReader(raw))
		r.Header.Set(botapi.HeaderSecretToken, "synthetic-secret")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("webhook got %d want %d", w.Code, want)
		}
	}
	count := func(want int, query string, args ...any) {
		t.Helper()
		var n int
		if e := db.QueryRow(query, args...).Scan(&n); e != nil || n != want {
			t.Fatalf("count %d want %d: %v", n, want, e)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, e := db.Exec(query, args...); e != nil {
			t.Fatal(e)
		}
	}
	now := time.Now().Unix() + 2
	dm := fmt.Sprintf(`{"update_id":10,"message":{"date":%d,"message_id":100,"chat":{"type":"private","id":50},"from":{"id":50,"first_name":"synthetic"},"text":"/start"}}`, now)
	if e = q.ActivateNative(ctx, nil); e != nil {
		t.Fatal(e)
	}
	if e = rt.register(ctx); e == nil || registers.Load() != 0 {
		t.Fatal("registered alongside MTProto")
	}
	send(dm, 503)
	const endpoint = "https://console.example/webhooks/telegram/bot/main"
	pending := func(context.Context) (originalwebhook.RemoteReceiver, error) {
		return originalwebhook.RemoteReceiver{Pending: 387}, nil
	}
	if e = q.ActivateWebhook(ctx, endpoint, pending); e == nil {
		t.Fatal("the old backlog became eligible without native receipts")
	}
	if e = q.PrepareWebhook(ctx, endpoint, pending); e == nil {
		t.Fatal("the old backlog passed the preparation check without native receipts")
	}
	count(0, "SELECT COUNT(*) FROM main_bot_webhook_handover WHERE bot_id=?", botID)
	before := strings.ReplaceAll(strings.ReplaceAll(dm, "\"update_id\":10", "\"update_id\":9"), "\"message_id\":100", "\"message_id\":99")
	recorded, e := mtproto.ParseWebhookEvent([]byte(before), botID)
	if e != nil {
		t.Fatal(e)
	}
	if allow, e := q.RecordNative(ctx, recorded); e != nil || !allow {
		t.Fatal("native receipt was not stored", allow, e)
	}
	stamp := time.Now().UnixMilli()
	exec("UPDATE main_bot_transport SET observed_since_ms=?,heartbeat_ms=? WHERE bot_id=?", stamp-time.Hour.Milliseconds(), stamp, botID)
	if e = q.PrepareWebhook(ctx, endpoint, func(context.Context) (originalwebhook.RemoteReceiver, error) {
		return originalwebhook.RemoteReceiver{}, nil
	}); e != nil {
		t.Fatal("an empty backlog with live native receipts should be ready", e)
	}
	if e = q.ActivateWebhook(ctx, endpoint, pending); e == nil {
		t.Fatal("a preparation for an empty backlog authorized a later backlog without retention coverage")
	}
	count(1, "SELECT COUNT(*) FROM main_bot_transport WHERE bot_id=? AND mode='mtproto'", botID)

	since := stamp - (25 * time.Hour).Milliseconds()
	exec("UPDATE main_bot_transport SET observed_since_ms=?,heartbeat_ms=? WHERE bot_id=?", since, stamp, botID)
	checking, respond := make(chan struct{}), make(chan struct{})
	prepared := make(chan error, 1)
	go func() {
		prepared <- q.PrepareWebhook(ctx, endpoint, func(call context.Context) (originalwebhook.RemoteReceiver, error) {
			close(checking)
			select {
			case <-respond:
				return pending(call)
			case <-call.Done():
				return originalwebhook.RemoteReceiver{}, call.Err()
			}
		})
	}()
	<-checking
	nativeCtx, releaseNative := context.WithTimeout(ctx, time.Second)
	_, liveErr := q.RecordNative(nativeCtx, recorded)
	releaseNative()
	close(respond)
	if liveErr != nil {
		t.Fatal("Telegram preparation blocked the live receiver", liveErr)
	}
	if e = <-prepared; e != nil {
		t.Fatal("live cutover verification", e)
	}
	count(1, "SELECT COUNT(*) FROM main_bot_transport WHERE bot_id=? AND mode='mtproto' AND observed_since_ms=?", botID, since)
	if e = rt.register(ctx); e == nil || registers.Load() != 0 {
		t.Fatal("preparation enabled Webhook registration alongside MTProto")
	}
	var expires int64
	if e = db.QueryRow("SELECT expires_ms FROM main_bot_webhook_handover WHERE bot_id=?", botID).Scan(&expires); e != nil {
		t.Fatal(e)
	}
	// Represent a Compose restart that took more than the live-heartbeat limit.
	last := stamp - time.Minute.Milliseconds()
	exec("UPDATE main_bot_transport SET heartbeat_ms=? WHERE bot_id=?", last, botID)
	exec("UPDATE main_bot_webhook_handover SET heartbeat_ms=? WHERE bot_id=?", last, botID)
	if e = q.PrepareWebhook(ctx, endpoint, pending); e == nil {
		t.Fatal("a stale receiver issued a new preparation record")
	}
	if e = q.ActivateWebhook(ctx, "https://another.example/webhooks/telegram/bot/main", pending); e == nil {
		t.Fatal("the prepared observation worked for a different endpoint")
	}
	exec("UPDATE main_bot_transport SET changed_ms=changed_ms+1 WHERE bot_id=?", botID)
	if e = q.ActivateWebhook(ctx, endpoint, pending); e == nil {
		t.Fatal("a replacement native receiver reused an earlier preparation")
	}
	exec("UPDATE main_bot_transport SET changed_ms=changed_ms-1,observed_since_ms=? WHERE bot_id=?", last, botID)
	if e = q.ActivateWebhook(ctx, endpoint, pending); e == nil {
		t.Fatal("an invalidated native observation reused the preparation")
	}
	exec("UPDATE main_bot_transport SET observed_since_ms=? WHERE bot_id=?", since, botID)
	exec("UPDATE main_bot_webhook_handover SET expires_ms=? WHERE bot_id=?", last, botID)
	if e = q.ActivateWebhook(ctx, endpoint, pending); e == nil {
		t.Fatal("an expired preparation was consumed")
	}
	exec("UPDATE main_bot_webhook_handover SET expires_ms=? WHERE bot_id=?", expires, botID)
	if e = q.ActivateWebhook(ctx, endpoint, pending); e != nil {
		t.Fatal(e)
	}
	count(0, "SELECT COUNT(*) FROM main_bot_webhook_handover WHERE bot_id=?", botID)
	if e = rt.register(ctx); e != nil {
		t.Fatal(e)
	}
	send(dm, 200)
	send(dm, 200)
	norm := mtproto.NewDispatcher(nil, nil)
	rec := &commandRecorder{}
	router := botcmd.NewRouter(botcmd.Deps{Config: cfg, BotClient: func() mtproto.Messenger { return rec }})
	var added, edited, members, requests int
	norm.OnNewMessage(func(c context.Context, m *mtproto.IncomingMessage) {
		if !mtproto.IsWebhookDelivery(c) {
			t.Error("missing delivery context")
		}
		if m.IsPrivate {
			router.HandleMessage(c, m)
		} else {
			added++
		}
	})
	norm.OnMessageEdited(func(c context.Context, m *mtproto.IncomingMessage) {
		edited++
		if m.Text != "revised" || len(m.Entities) != 1 || m.Entities[0].URL != "https://example.test" {
			t.Error("edited entity missing")
		}
	})
	norm.OnParticipant(func(_ context.Context, v mtproto.ParticipantEvent) {
		if v.UserID != 641 || !v.IsPresent {
			t.Error("incorrect welcome subject")
		}
		members++
	})
	norm.OnJoinRequest(func(_ context.Context, v mtproto.JoinRequestEvent) {
		if v.UserID != 645 || v.HasQueryID {
			t.Error("incorrect join request")
		}
		requests++
	})
	norm.OnCallbackQuery(func(c context.Context, v mtproto.CallbackEvent) {
		if strings.HasPrefix(v.DataString(), botcmd.MenuCallbackPrefix+":") {
			mtproto.NoteWebhookError(c, router.HandleMenuCallback(c, v))
			return
		}
		if v.SenderID != 50 || v.DataString() != "fixture" {
			t.Error("bad callback")
		}
		if e := new(mtproto.Client).AnswerCallback(c, v.QueryID, "checked", false); e != nil {
			t.Fatal(e)
		}
	})
	deliver := func(c context.Context, v mtproto.WebhookEvent) error {
		return norm.DispatchWebhook(c, v, func(c context.Context, id, text string, alert bool) error {
			var ok bool
			return api.CallMethod(c, "139:synthetic", "answerCallbackQuery", map[string]any{"callback_query_id": id, "text": text, "show_alert": alert}, &ok)
		})
	}
	step := func() {
		t.Helper()
		v, e := q.ProcessOne(ctx, deliver)
		if !v || e != nil {
			t.Fatal("original worker", v, e)
		}
	}
	if e = q.ActivateNative(ctx, func(context.Context) error { return nil }); e == nil {
		t.Fatal("unconsumed work lost on rollback")
	}
	step()
	if rec.sends != 1 || rec.reply == "" {
		t.Fatal("original command not executed", rec.sends)
	}
	send(before, 200)
	step()
	if rec.sends != 1 {
		t.Fatal("Bot API retried a message already received through MTProto")
	}
	count(1, "SELECT COUNT(*) FROM original_main_updates WHERE bot_id=? AND update_id=9 AND status='discarded' AND body IS NULL", botID)
	defaultCtx := tenant.WithContext(ctx, tenant.DefaultSelfHostedContext("fixture", "en-US"))
	ten, comm, e := rt.repo.CreateTenant(ctx, "other", "Other", "en-US", "UTC")
	if e != nil {
		t.Fatal(e)
	}
	foreignCtx := tenant.WithContext(ctx, tenant.Context{TenantID: ten.ID, CommunityID: comm.ID})
	ac, e := rt.repo.BindManagedChat(defaultCtx, tenant.DefaultCommunityID, dc, tenant.ChatTypeChannel, "A", "")
	if e != nil {
		t.Fatal(e)
	}
	bc, e := rt.repo.BindManagedChat(foreignCtx, comm.ID, fc, tenant.ChatTypeChannel, "B", "")
	if e != nil {
		t.Fatal(e)
	}
	gc, e := rt.repo.BindManagedChat(defaultCtx, tenant.DefaultCommunityID, -1000000000140, tenant.ChatTypeSupergroup, "Group", "")
	if e != nil {
		t.Fatal(e)
	}
	arch := knowledgearchive.NewStore(pdb.Scoped(), d)
	rt.UseArchive(arch)
	if _, e = arch.SetEnabled(foreignCtx, *bc, true); e != nil {
		t.Fatal(e)
	}
	post := func(up, chat int64, field, text string) string {
		return fmt.Sprintf(`{"update_id":%d,"%s":{"chat":{"type":"channel","id":%d},"date":%d,"edit_date":%d,"message_id":6,"text":"%s","entities":[{"type":"text_link","offset":0,"length":3,"url":"https://example.test"}]}}`, up, field, chat, now, now+1, text)
	}
	send(post(20, fc, "channel_post", "FOREIGN_PRIVATE_FIXTURE"), 200)
	count(1, "SELECT COUNT(*) FROM original_main_updates WHERE bot_id=? AND update_id=20 AND tenant_id=? AND body IS NULL", botID, ten.ID)
	worked, e := rt.ProcessOne(ctx)
	if !worked || e != nil {
		t.Fatal("tenant consumer", worked, e)
	}
	count(1, "SELECT COUNT(*) FROM private_knowledge_sources WHERE tenant_id=? AND content='FOREIGN_PRIVATE_FIXTURE'", ten.ID)
	send(post(22, dc, "edited_channel_post", "revised"), 200)
	step()
	send(post(21, dc, "channel_post", "stale"), 200)
	step()
	if edited != 1 || added != 0 {
		t.Fatal("out-of-order post regression", edited, added)
	}
	cb := fmt.Sprintf(`{"update_id":30,"callback_query":{"id":"opaque-fixture-callback","from":{"id":50},"data":"fixture","message":{"message_id":100,"date":%d,"from":{"id":139,"is_bot":true},"chat":{"type":"private","id":50}}}}`, now)
	send(cb, 200)
	step()
	send(strings.Replace(cb, `"update_id":30`, `"update_id":31`, 1), 200)
	step()
	if answers.Load() != 1 {
		t.Fatal("duplicate callback")
	}
	group := fmt.Sprintf(`{"id":%d,"type":"supergroup"}`, gc.TelegramChatID)
	send(fmt.Sprintf(`{"update_id":40,"message":{"message_id":8,"date":%d,"chat":%s,"from":{"id":50},"new_chat_members":[{"id":641}]}}`, now, group), 200)
	send(fmt.Sprintf(`{"update_id":41,"chat_member":{"date":%d,"chat":%s,"from":{"id":50},"old_chat_member":{"status":"left","user":{"id":641}},"new_chat_member":{"status":"member","user":{"id":641}}}}`, now, group), 200)
	step()
	step()
	send(fmt.Sprintf(`{"update_id":42,"chat_join_request":{"date":%d,"chat":%s,"from":{"id":645},"user_chat_id":450}}`, now, group), 200)
	step()
	if members != 1 || requests != 1 {
		t.Fatal("membership callbacks", members, requests)
	}
	// Reassignment after capture fences both the original and the hosted consumer.
	replay := post(49, dc, "channel_post", "must not enter reassigned archive")
	if _, e = q.Capture(ctx, 49, []byte(replay)); e != nil {
		t.Fatal(e)
	}
	if e = rt.repo.RemoveManagedChat(defaultCtx, tenant.DefaultCommunityID, ac.ID); e != nil {
		t.Fatal(e)
	}
	rebound, e := rt.repo.BindManagedChat(foreignCtx, comm.ID, dc, tenant.ChatTypeChannel, "replacement", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = arch.SetEnabled(foreignCtx, *rebound, true); e != nil {
		t.Fatal(e)
	}
	send(replay, 200)
	step()
	count(1, "SELECT COUNT(*) FROM original_main_updates WHERE update_id=49 AND status='discarded' AND body IS NULL")
	count(1, "SELECT COUNT(*) FROM telegram_webhook_inbox WHERE update_id=49 AND status='ignored'")
	// An interrupted dispatch is never re-entered by another process.
	panicDM := strings.Replace(strings.Replace(dm, `"update_id":10`, `"update_id":88`, 1), `"message_id":100`, `"message_id":108`, 1)
	send(panicDM, 200)
	v, e := q.ProcessOne(ctx, func(context.Context, mtproto.WebhookEvent) error { panic("synthetic interrupted effect") })
	if !v || e != nil {
		t.Fatal(v, e)
	}
	count(1, "SELECT COUNT(*) FROM original_main_updates WHERE update_id=88 AND status='uncertain' AND body IS NULL")
	if v, e = q.ProcessOne(ctx, deliver); v || e != nil {
		t.Fatal("replayed uncertain")
	}
	uid := database.NewUUIDv7Hex()
	exec("INSERT INTO platform_users(id,username,display_name) VALUES(?,'foreign-dm','foreign')", uid)
	exec("INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')", ten.ID, uid)
	exec("INSERT INTO user_identities(id,user_id,provider,subject) VALUES(?,?,'telegram_oidc','69')", database.NewUUIDv7Hex(), uid)
	otherDM := strings.ReplaceAll(strings.ReplaceAll(dm, `"update_id":10`, `"update_id":90`), `"id":50`, `"id":69`)
	send(otherDM, 200)
	count(1, "SELECT COUNT(*) FROM original_main_updates WHERE update_id=90 AND chat_id=0 AND body IS NULL AND status='ignored'")

	// The original receipt can commit before the managed inbox writes its receipt.
	// Even during that window a replay cannot change a rejected group into a private picker.
	exec("UPDATE tenants SET status='cooling' WHERE id=?", ten.ID)
	retiredPost := post(96, fc, "channel_post", "do not retain the retired peer")
	if got, err := q.Capture(ctx, 96, []byte(retiredPost)); err != nil || !got.RejectHosted {
		t.Fatal("retired group capture", got, err)
	}
	count(1, `SELECT COUNT(*) FROM original_main_updates WHERE bot_id=? AND update_id=96 AND chat_id<0 AND chat_id<>?
		AND tenant_id IS NULL AND community_id='' AND asset_id='' AND body IS NULL AND status='ignored'`, botID, fc)
	count(0, "SELECT COUNT(*) FROM telegram_webhook_inbox WHERE bot_id=? AND update_id=96", botID)
	exec("INSERT INTO original_main_updates(bot_id,update_id,chat_id,status,created_ms) VALUES(?,97,?,'ignored',?)", botID, fc, time.Now().UnixMilli())
	exec("UPDATE tenants SET status='active' WHERE id=?", ten.ID)
	if got, err := q.Capture(ctx, 96, []byte(retiredPost)); err != nil || !got.RejectHosted {
		t.Fatal("retired group replay after reactivation", got, err)
	}
	owner := tenant.WithContext(ctx, tenant.Context{TenantID: ten.ID, CommunityID: comm.ID, ActorID: uid})
	challenge, e := rt.onboarding.CreateBindChallenge(owner, comm.ID, botID, "FixtureBot")
	if e != nil {
		t.Fatal(e)
	}
	picker := func(updateID int) string {
		return fmt.Sprintf(`{"update_id":%d,"message":{"date":%d,"message_id":600,"chat":{"type":"private","id":69},"from":{"id":69},"text":%q}}`,
			updateID, now, "/start "+tenantstore.BindTokenPrefix+challenge.Token)
	}
	send(picker(96), 200)
	send(picker(97), 200)
	count(2, "SELECT COUNT(*) FROM telegram_webhook_inbox WHERE bot_id=? AND update_id IN (96,97) AND tenant_id='' AND status='ignored'", botID)
	count(0, "SELECT COUNT(*) FROM chat_bind_challenges WHERE tenant_id=? AND actor_id=? AND telegram_user_id IS NOT NULL", ten.ID, uid)
	legitimateRetry := picker(98)
	if got, err := q.Capture(ctx, 98, []byte(legitimateRetry)); err != nil || got.Chat != 0 || got.RejectHosted {
		t.Fatal("private receipt must allow hosted retry", got, err)
	}
	send(legitimateRetry, 200)
	count(1, "SELECT COUNT(*) FROM telegram_webhook_inbox WHERE bot_id=? AND update_id=98 AND tenant_id=? AND kind='picker' AND status='pending'", botID, ten.ID)

	keys, e := crypto.NewKeyRing("test", map[string][32]byte{"test": {41}})
	if e != nil {
		t.Fatal(e)
	}
	attach := func(c *config.Config) *botcmd.Router {
		t.Helper()
		detach, err := c.AttachDocument(ctx, runtimeconfig.New(pdb.Scoped(), keys, d, nil))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(detach)
		menus := botcmd.NewSharedMenuSessions(sessions.NewStore(pdb.Scoped(), d), keys, botID)
		return botcmd.NewRouter(botcmd.Deps{Config: c, BotClient: func() mtproto.Messenger { return rec }, SharedMenus: menus})
	}
	router = attach(cfg)
	privateMessage := func(update int, text string) {
		t.Helper()
		send(fmt.Sprintf(`{"update_id":%d,"message":{"date":%d,"message_id":%d,"chat":{"type":"private","id":50},"from":{"id":50},"text":%q}}`,
			update, now, 600+update, text), 200)
		step()
	}
	privateMessage(91, "/setaicfg")
	if len(rec.options.Buttons) != 0 || !strings.Contains(rec.reply, "WebUI") {
		t.Fatal("SaaS AI settings did not use the model catalog")
	}
	privateMessage(92, "/db_clear CONFIRM")
	if len(rec.options.Buttons) != 0 {
		t.Fatal("a SaaS command offered global database clearing")
	}
	if _, e = router.ExecuteWebUICommand(ctx, "db_clear", nil, true, botcmd.DangerConfirmText, "synthetic"); e == nil {
		t.Fatal("SaaS command execution accepted global database clearing")
	}
	privateMessage(93, "/setprompt")
	var button string
	for _, row := range rec.options.Buttons {
		for _, candidate := range row {
			if strings.HasPrefix(candidate.Data, "mainbot:run:") {
				button = candidate.Data
			}
		}
	}
	if button == "" {
		t.Fatal("summary prompt confirmation missing")
	}
	message := 100 + rec.sends
	var stored string
	if e := db.QueryRow(`SELECT CAST(payload AS CHAR) FROM interactive_sessions
		WHERE tenant_id=? AND session_kind=? AND actor_id=50`, tenant.DefaultTenantID, sessions.KindMainBotMenu).Scan(&stored); e != nil ||
		strings.Contains(stored, strings.TrimPrefix(button, "mainbot:run:")) || strings.Contains(stored, "setprompt") {
		t.Fatal("menu confirmation did not persist as encrypted state", e)
	}
	next := t.TempDir()
	nextEnv := filepath.Join(next, ".env")
	envContent, e := os.ReadFile(env)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(nextEnv, envContent, 0600); e != nil {
		t.Fatal(e)
	}
	nextCfg := config.New(nextEnv, filepath.Join(next, "config.json"))
	router = attach(nextCfg)
	sends := rec.sends
	if e := router.HandleMenuCallback(foreignCtx, mtproto.CallbackEvent{ChatID: 50, SenderID: 50, MessageID: message, Data: []byte(button)}); e != nil || rec.sends != sends {
		t.Fatal("another tenant could claim the menu", e)
	}
	send(fmt.Sprintf(`{"update_id":94,"callback_query":{"id":"fixture-menu-confirm","from":{"id":50},"data":%q,"message":{"message_id":%d,"date":%d,"from":{"id":139,"is_bot":true},"chat":{"type":"private","id":50}}}}`,
		button, message, now), 200)
	step()
	if rec.sends != sends+1 || len(rec.options.Buttons) != 1 || !strings.HasPrefix(rec.options.Buttons[0][0].Data, "mainbot:cancel:") {
		t.Fatal("replacement router did not resume the menu")
	}
	if e := router.HandleMenuCallback(defaultCtx, mtproto.CallbackEvent{ChatID: 50, SenderID: 50, MessageID: message, Data: []byte(button)}); e != nil || rec.sends != sends+1 {
		t.Fatal("confirmation was replayable", e)
	}
	router = botcmd.NewRouter(botcmd.Deps{Config: cfg, BotClient: func() mtproto.Messenger { return rec },
		SharedMenus: botcmd.NewSharedMenuSessions(sessions.NewStore(pdb.Scoped(), d), keys, botID)})
	privateMessage(95, "Synthetic shared summary prompt")
	if e := nextCfg.RefreshDocument(ctx); e != nil {
		t.Fatal(e)
	}
	if updated, e := nextCfg.GetPrompt(config.PromptSummary); e != nil || updated != "Synthetic shared summary prompt" {
		t.Fatal("prompt was not shared by the original Bot workers", e)
	}
	count(0, "SELECT COUNT(*) FROM interactive_sessions WHERE tenant_id=? AND session_kind=? AND actor_id=50", tenant.DefaultTenantID, sessions.KindMainBotMenu)

	if e = q.ActivateNative(ctx, func(context.Context) error { return errors.New("remote webhook active") }); e == nil {
		t.Fatal("enabled duplicate receiver")
	}
	if e = q.ActivateNative(ctx, func(context.Context) error { return nil }); !errors.Is(e, originalwebhook.ErrHostedInboxNotDrained) {
		t.Fatal("rollback did not wait for the hosted picker", e)
	}
	if worked, err := rt.processOne(ctx, " AND i.update_id=?", 98); err != nil || !worked {
		t.Fatal("the outgoing worker did not drain its hosted picker", worked, err)
	}
	count(1, "SELECT COUNT(*) FROM telegram_webhook_inbox WHERE bot_id=? AND update_id=98 AND status='done'", botID)
	if e = q.ActivateNative(ctx, func(context.Context) error { return nil }); e != nil {
		t.Fatal(e)
	}
	send(dm, 503)
	if e = rt.register(ctx); e == nil {
		t.Fatal("registered after rollback")
	}
}

func TestMySQLOriginalWebhookProtectedPayloads(t *testing.T) {
	withMySQLIngress(t, func(t *testing.T, db *sql.DB, _ database.Dialect) {
		ctx := t.Context()
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		oldKeys, err := crypto.NewKeyRing("old", map[string][32]byte{"old": {9}})
		must(err)
		newOnly, err := crypto.NewKeyRing("new", map[string][32]byte{"new": {12}})
		must(err)
		rotated, err := crypto.NewKeyRing("new", map[string][32]byte{"old": {9}, "new": {12}})
		must(err)
		const botID = int64(139)
		pdb := database.NewPlatformDB(db)
		queue := originalwebhook.New(pdb, botID, oldKeys, originalwebhook.Policy{})
		noKeys := originalwebhook.New(pdb, botID, nil, originalwebhook.Policy{})
		drifted := originalwebhook.New(pdb, botID, newOnly, originalwebhook.Policy{})
		worker := originalwebhook.New(pdb, botID, rotated, originalwebhook.Policy{})
		must(queue.ActivateWebhook(ctx, "https://fixture.test/webhooks/telegram/bot/main", func(context.Context) (originalwebhook.RemoteReceiver, error) {
			return originalwebhook.RemoteReceiver{}, nil
		}))
		wire := func(id, chat int64, value string) []byte {
			return []byte(fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":%d,"chat":{"id":%d,"type":"private"},"from":{"id":%d},"text":%q}}`,
				id, id, time.Now().Unix(), chat, chat, value))
		}
		receipt := func(id int64) (string, int64, []byte) {
			t.Helper()
			var status string
			var lease int64
			var body []byte
			must(db.QueryRowContext(ctx, `SELECT status,lease_ms,body FROM original_main_updates
				WHERE tenant_id=? AND bot_id=? AND update_id=?`, tenant.DefaultTenantID, botID, id).Scan(&status, &lease, &body))
			return status, lease, body
		}
		exec := func(query string, args ...any) {
			t.Helper()
			_, err := db.ExecContext(ctx, query, args...)
			must(err)
		}
		var delivered []string
		receive := func(_ context.Context, event mtproto.WebhookEvent) error {
			delivered = append(delivered, event.Message.Text)
			return nil
		}
		process := func() {
			t.Helper()
			worked, err := worker.ProcessOne(ctx, receive)
			if !worked || err != nil {
				t.Fatal("worker did not consume the eligible queue entry", worked, err)
			}
		}
		if _, err := noKeys.Capture(ctx, 1, wire(1, 50, "private text")); err == nil {
			t.Fatal("received private content without a queue key")
		}
		var rows int
		must(db.QueryRow("SELECT COUNT(*) FROM original_main_updates WHERE bot_id=?", botID).Scan(&rows))
		if rows != 0 {
			t.Fatal("failed capture stored an update")
		}
		for _, sample := range []struct {
			id, chat int64
			message  string
		}{{2, 50, "synthetic private input"}, {3, 50, "same chat next"}, {4, 52, "another chat"}} {
			_, err := queue.Capture(ctx, sample.id, wire(sample.id, sample.chat, sample.message))
			must(err)
		}
		status, _, protected := receipt(2)
		if status != "pending" || len(protected) == 0 || bytes.Contains(protected, []byte("synthetic private input")) || bytes.Contains(protected, []byte(`"kind":"message"`)) {
			t.Fatal("original update was stored in cleartext")
		}
		if _, err := drifted.ProcessOne(ctx, receive); err == nil || len(delivered) != 0 {
			t.Fatal("worker with a mismatched key handled the update")
		}
		if status, lease, body := receipt(2); status != "pending" || lease <= time.Now().UnixMilli() || !bytes.Equal(body, protected) {
			t.Fatal("key mismatch did not retain and defer the encrypted update")
		}
		process()
		if len(delivered) != 1 || delivered[0] != "another chat" {
			t.Fatal("a key error blocked another chat or lost chat ordering")
		}
		if worked, err := worker.ProcessOne(ctx, receive); worked || err != nil {
			t.Fatal("same-chat update passed an earlier deferred delivery", worked, err)
		}
		exec("UPDATE original_main_updates SET lease_ms=0 WHERE tenant_id=? AND bot_id=? AND update_id=2", tenant.DefaultTenantID, botID)
		process()
		process()
		if len(delivered) != 3 || delivered[1] != "synthetic private input" || delivered[2] != "same chat next" {
			t.Fatal("rotated worker did not recover the original sequence")
		}
		if status, _, body := receipt(2); status != "delivered" || body != nil {
			t.Fatal("completed update retained its body")
		}

		copied := wire(5, 50, "different update")
		_, err = queue.Capture(ctx, 5, copied)
		must(err)
		exec("UPDATE original_main_updates SET body=? WHERE tenant_id=? AND bot_id=? AND update_id=5", protected, tenant.DefaultTenantID, botID)
		if _, err := worker.ProcessOne(ctx, receive); err == nil || len(delivered) != 3 {
			t.Fatal("ciphertext was accepted under a different update identity")
		}
		exec("UPDATE original_main_updates SET lease_ms=0,created_ms=? WHERE tenant_id=? AND bot_id=? AND update_id=5",
			time.Now().Add(-25*time.Hour).UnixMilli(), tenant.DefaultTenantID, botID)
		process()
		if status, _, body := receipt(5); status != "discarded" || body != nil || len(delivered) != 3 {
			t.Fatal("expired inaccessible data was retained or dispatched")
		}

		legacy := wire(6, 50, "legacy pending")
		_, err = queue.Capture(ctx, 6, legacy)
		must(err)
		event, err := mtproto.ParseWebhookEvent(legacy, botID)
		must(err)
		plain, err := json.Marshal(event)
		must(err)
		exec("UPDATE original_main_updates SET body=? WHERE tenant_id=? AND bot_id=? AND update_id=6", plain, tenant.DefaultTenantID, botID)
		process()
		if len(delivered) != 4 || delivered[3] != "legacy pending" {
			t.Fatal("replacement could not finish an earlier receiver's pending row")
		}
	})
}
