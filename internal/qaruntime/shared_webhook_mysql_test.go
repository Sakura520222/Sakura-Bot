package qaruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/webapi"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
	"github.com/go-sql-driver/mysql"
	"github.com/go-telegram/bot"
)

func TestSharedQAWebhookChild(t *testing.T) {
	dir := os.Getenv("SAKURA_TEST_QA_WORKER")
	if dir == "" {
		t.Skip("child of TestMySQLOriginalQAWebhookProcesses")
	}
	upstream := os.Getenv("SAKURA_TEST_QA_API")
	if !strings.HasPrefix(upstream, "http://127.0.0.1:") {
		t.Fatal("fake Telegram server required")
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go func() {
		timer := time.NewTicker(30 * time.Millisecond)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				if _, e := os.Stat(filepath.Join(dir, "stop")); e == nil {
					stop()
					return
				}
			}
		}
	}()
	cfg := config.New(filepath.Join(dir, "service.env"), filepath.Join(dir, "config.json"))
	if code := runQA(ctx, stop, cfg, tg.NewDirectBotAPI(tg.WithDirectBaseURL(upstream)), []bot.Option{bot.WithServerURL(upstream)}); code != 0 {
		t.Fatalf("QA exit code %d", code)
	}
}
func TestMySQLOriginalQAWebhookProcesses(t *testing.T) {
	db := isolatedQABillingDB(t)
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	cfgSQL, e := mysql.ParseDSN(os.Getenv("MYSQL_TEST_DSN"))
	must(e)
	host, port, e := net.SplitHostPort(cfgSQL.Addr)
	must(e)
	var name string
	must(db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&name))
	if !strings.HasPrefix(name, "sakura_qa_entry_") {
		t.Fatal("disposable schema required")
	}
	migrations := tenantstore.P0Migrations()
	qaReplicas := slices.IndexFunc(migrations, func(m database.Migration) bool { return m.Version == 45 })
	if qaReplicas < 0 {
		t.Fatal("QA replica migration missing")
	}
	mig, e := database.NewMigrationRunner(migrations[:qaReplicas]...)
	must(e)
	mig.LockName = "qa-web-" + database.NewUUIDv7Hex()
	_, e = mig.Apply(ctx, db)
	must(e)
	mainObserved, mainHeartbeat := int64(1700000000000), int64(1700001200000)
	_, e = db.ExecContext(ctx, `INSERT INTO main_bot_transport(bot_id,mode,changed_ms,observed_since_ms,heartbeat_ms)
		VALUES(82,'mtproto',?,?,?)`, mainObserved, mainObserved, mainHeartbeat)
	must(e)
	_, e = db.ExecContext(ctx, `INSERT INTO telegram_qa_transports(bot_id,mode,updated_at) VALUES(81,'polling',?)`, mainObserved)
	must(e)
	upgraded, e := database.NewMigrationRunner(migrations...)
	must(e)
	upgraded.LockName = mig.LockName
	_, e = upgraded.Apply(ctx, db)
	must(e)
	var mainMode, qaMode string
	var observed, heartbeat, modeUpdated int64
	must(db.QueryRowContext(ctx, `SELECT mode,observed_since_ms,heartbeat_ms FROM main_bot_transport WHERE bot_id=82`).
		Scan(&mainMode, &observed, &heartbeat))
	must(db.QueryRowContext(ctx, `SELECT mode,updated_at FROM telegram_qa_transports WHERE bot_id=81`).Scan(&qaMode, &modeUpdated))
	if mainMode != "mtproto" || observed != mainObserved || heartbeat != mainHeartbeat || qaMode != "polling" || modeUpdated != mainObserved {
		t.Fatal("the QA migration changed existing bot transport metadata")
	}
	dir := t.TempDir()
	envfile := filepath.Join(dir, "service.env")
	listener, e := net.Listen("tcp", "127.0.0.1:0")
	must(e)
	internal := listener.Addr().String()
	must(listener.Close())
	listener, e = net.Listen("tcp", "127.0.0.1:0")
	must(e)
	replacementInternal := listener.Addr().String()
	must(listener.Close())
	var sent, otherSent, idleSent, notificationProbe, polls, registered, outstanding atomic.Int32
	var flood, lost, titleSeen, holdPhoto atomic.Bool
	photoSending, releasePhoto := make(chan struct{}), make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/bot81:fixture/getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":81,"is_bot":true,"first_name":"QA","username":"synthetic_qa_bot"}}`)
		case "/bot81:fixture/setMyCommands":
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/bot81:fixture/sendMessage":
			if e := r.ParseMultipartForm(2 << 20); e != nil {
				t.Error(e)
			}
			chat := r.FormValue("chat_id")
			if (chat != "729" && chat != "730" && chat != "731") || r.FormValue("text") == "" {
				t.Error("unexpected legacy message target or body")
			}
			if chat == "729" && holdPhoto.Swap(false) {
				close(photoSending)
				select {
				case <-releasePhoto:
				case <-r.Context().Done():
					return
				}
			}
			if flood.Swap(false) {
				w.WriteHeader(429)
				fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":1}}`)
				return
			}
			if strings.Contains(r.FormValue("text"), "synthetic submission title") {
				titleSeen.Store(true)
			}
			if r.FormValue("text") == "fixture notification ready" {
				notificationProbe.Add(1)
			} else if chat == "729" {
				sent.Add(1)
			} else if chat == "730" {
				otherSent.Add(1)
			} else if chat == "731" {
				idleSent.Add(1)
			}
			if lost.Swap(false) {
				fmt.Fprint(w, "lost telegram receipt")
				return
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":51,"date":100,"chat":{"id":%s,"type":"private"}}}`, chat)
		case "/bot81:fixture/getUpdates":
			polls.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":[]}`)
		case "/bot81:fixture/getWebhookInfo":
			fmt.Fprintf(w, `{"ok":true,"result":{"url":"","pending_update_count":%d}}`, outstanding.Load())
		case "/bot81:fixture/setWebhook":
			var settings struct {
				URL     string   `json:"url"`
				Secret  string   `json:"secret_token"`
				Drop    bool     `json:"drop_pending_updates"`
				Max     int      `json:"max_connections"`
				Updates []string `json:"allowed_updates"`
			}
			if err := json.NewDecoder(r.Body).Decode(&settings); err != nil || settings.Drop || settings.Max != 1 ||
				settings.URL != "https://wiki.example.com/webhooks/telegram/bot/assistant" || settings.Secret != "qa-fixture-secret" ||
				!strings.Contains(strings.Join(settings.Updates, ","), "callback_query") {
				t.Error("original QA registration options were invalid", err)
			}
			registered.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		default:
			t.Errorf("unexpected call to fixture %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	envtext := "SAKURA_DEPLOY_MODE=saas\nQA_BOT_TRANSPORT=webhook\nQA_BOT_EXEC_MODE=external\nQA_BOT_ENABLED=true\nTELEGRAM_BOT_TOKEN=82:main\nQA_BOT_TOKEN=81:fixture\nHOSTED_ASSISTANT_BOT_TOKEN=81:fixture\nASSISTANT_WEBHOOK_SECRET=qa-fixture-secret\nTELEGRAM_WEBHOOK_SECRET=separate-main\nASSISTANT_WEBHOOK_PUBLIC_URL=https://wiki.example.com/webhooks/telegram/bot/assistant\nINTERNAL_SERVICE_SECRET=independent-fixture\nSAKURA_MASTER_KEK=" + strings.Repeat("17", 32) + "\nWIKI_ASSISTANT_ENABLED=true\nWEBUI_ENABLED=false\nWIKI_ASSISTANT_BIND=" + internal + "\nWIKI_RESEARCH_URL=" + remote.URL + "\nREDIS_URL=\nMYSQL_HOST=" + host + "\nMYSQL_PORT=" + port + "\nMYSQL_DATABASE=" + name + "\nMYSQL_USER=" + cfgSQL.User + "\n"
	envtext += "WIKI_LOGIN_ENABLED=true\nWIKI_LOGIN_ORIGIN=https://wiki.example.com\nWIKI_TELEGRAM_CLIENT_SECRET=client-fixture\nLLM_BASE_URL=" + remote.URL + "\nLLM_API_KEY=fixture\nDEEPSEEK_API_KEY=\nEMBEDDING_API_KEY=\nRERANKER_API_KEY=\n"
	envtext += "MYSQL_QA_POOL_SIZE=1\n"
	must(os.WriteFile(envfile, []byte(envtext), 0600))
	rawConfig, e := json.Marshal(map[string]any{
		"ai_profiles": map[string]any{
			"vision-fixture": map[string]any{
				"name": "Vision", "provider": "openai", "api_key": "fixture",
				"base_url": remote.URL, "model": "fixture-chat", "supports_vision": true,
			},
		},
		"ai_routing": map[string]any{"assistant": map[string]any{"profile_id": "vision-fixture"}},
	})
	must(e)
	must(os.WriteFile(filepath.Join(dir, "config.json"), rawConfig, 0600))
	replacementDir := t.TempDir()
	replacementEnv := strings.Replace(envtext, "WIKI_ASSISTANT_BIND="+internal+"\n", "WIKI_ASSISTANT_BIND="+replacementInternal+"\n", 1)
	must(os.WriteFile(filepath.Join(replacementDir, "service.env"), []byte(replacementEnv), 0600))
	must(os.WriteFile(filepath.Join(replacementDir, "config.json"), rawConfig, 0600))
	cfg := config.New(envfile, filepath.Join(dir, "config.json"))
	if login := wiki.LoginConfigFrom(cfg); login == nil || login.ClientID != "81" {
		t.Fatal("central OIDC did not keep original QA identity")
	}
	pdb := database.NewPlatformDB(db)
	api := tg.NewDirectBotAPI(tg.WithDirectBaseURL(remote.URL))
	rt, e := botingress.NewQAWebhookAssistant(cfg, pdb, database.DialectMySQL, api, nil)
	must(e)
	web := webapi.New(webapi.Deps{Config: cfg, HostedAssistant: rt, DirectBotAPI: api, TenantRepo: tenantstore.NewRepository(pdb), ControlPlane: true})
	defer web.ClosePrivateKnowledge()
	intake := httptest.NewServer(web)
	defer intake.Close()
	postJSON := func(raw, secret string) int {
		t.Helper()
		req, e := http.NewRequestWithContext(ctx, "POST", intake.URL+config.QAWebhookPath, strings.NewReader(raw))
		must(e)
		req.Header.Set(botapi.HeaderSecretToken, secret)
		res, e := intake.Client().Do(req)
		must(e)
		defer res.Body.Close()
		return res.StatusCode
	}
	post := func(id, chat, user int64, text, secret string) int {
		t.Helper()
		typ := "private"
		if chat < 0 {
			typ = "supergroup"
		}
		entities := ""
		if strings.HasPrefix(text, "/") {
			word := strings.Fields(text)[0]
			entities = fmt.Sprintf(`,"entities":[{"type":"bot_command","offset":0,"length":%d}]`, len(word))
		}
		raw := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":%d,"chat":{"id":%d,"type":%q},"from":{"id":%d,"is_bot":false,"first_name":"fixture"},"text":%q%s}}`, id, id, time.Now().Unix(), chat, typ, user, text, entities)
		return postJSON(raw, secret)
	}
	if code := post(50, 729, 729, "/start", "wrong"); code != 401 {
		t.Fatal("invalid webhook secret", code)
	}
	// Polling ownership rejects an old WebUI without accepting or deleting data.
	must(botingress.SelectQATransport(ctx, pdb, 81, false))
	if code := post(51, 729, 729, "/start", "qa-fixture-secret"); code != 503 {
		t.Fatal("overlapping receiver", code)
	}
	must(botingress.SelectQATransport(ctx, pdb, 81, true))
	endpoint := cfg.Env.Get("ASSISTANT_WEBHOOK_PUBLIC_URL")
	if err := rt.RegisterSharedQA(ctx, endpoint, allUpdateTypes); err == nil || registered.Load() != 0 {
		t.Fatal("registration succeeded without a QA process lease")
	}
	for range 2 {
		if code := post(51, 729, 729, "/start", "qa-fixture-secret"); code != 200 {
			t.Fatal("webhook intake", code)
		}
	}
	var payload string
	var count int
	must(db.QueryRow(`SELECT COUNT(*),COALESCE(MAX(payload),'') FROM telegram_webhook_inbox WHERE account_id='assistant' AND bot_id=81 AND update_id=51 AND kind='qa_legacy' AND status='pending'`).Scan(&count, &payload))
	if count != 1 || !strings.Contains(payload, "qa_update") || strings.Contains(payload, "/start") || strings.Contains(payload, "first_name") {
		t.Fatal("lost or plaintext original update")
	}
	if err := botingress.SelectQATransport(ctx, pdb, 81, false); err == nil {
		t.Fatal("polling cutover abandoned a pending webhook")
	}
	// A formerly unbound source cannot be handed to the legacy dispatcher after it changes owners.
	if code := post(52, -1001222333, 730, "/help", "qa-fixture-secret"); code != 200 {
		t.Fatal(code)
	}
	repo := tenantstore.NewRepository(pdb)
	tn, cm, e := repo.CreateTenant(ctx, "external", "External", "en-US", "UTC")
	must(e)
	actor := tenant.WithContext(ctx, tenant.Context{TenantID: tn.ID, CommunityID: cm.ID, ActorID: "fixture"})
	_, e = repo.BindManagedChat(actor, cm.ID, -1001222333, tenant.ChatTypeSupergroup, "owned", "")
	must(e)
	if code := post(53, -1001222333, 730, "secret foreign payload", "qa-fixture-secret"); code != 200 {
		t.Fatal(code)
	}
	must(db.QueryRow(`SELECT status,payload FROM telegram_webhook_inbox WHERE account_id='assistant' AND bot_id=81 AND update_id=53`).Scan(new(string), &payload))
	if payload != "" {
		t.Fatal("foreign content retained")
	}
	binary, e := os.Executable()
	must(e)
	type qaProcess struct {
		exited chan struct{}
		dir    string
		proc   *os.Process
		killed bool
		err    error
		logs   bytes.Buffer
	}
	startChild := func(dir string) *qaProcess {
		t.Helper()
		stopPath := filepath.Join(dir, "stop")
		if e := os.Remove(stopPath); e != nil && !os.IsNotExist(e) {
			t.Fatal(e)
		}
		childCtx, abort := context.WithTimeout(context.Background(), 100*time.Second)
		cmd := exec.CommandContext(childCtx, binary, "-test.run=^TestSharedQAWebhookChild$", "-test.v")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "SAKURA_TEST_QA_WORKER="+dir, "SAKURA_TEST_QA_API="+remote.URL, "MYSQL_PASSWORD="+cfgSQL.Passwd)
		child := &qaProcess{exited: make(chan struct{}), dir: dir}
		cmd.Stdout, cmd.Stderr = &child.logs, &child.logs
		must(cmd.Start())
		child.proc = cmd.Process
		go func() { child.err = cmd.Wait(); close(child.exited) }()
		t.Cleanup(func() {
			defer abort()
			select {
			case <-child.exited:
			default:
				_ = os.WriteFile(stopPath, nil, 0600)
				select {
				case <-child.exited:
				case <-time.After(8 * time.Second):
					abort()
					<-child.exited
				}
			}
			if child.err != nil && !child.killed {
				t.Errorf("QA process: %v\n%s", child.err, child.logs.String())
			}
		})
		return child
	}
	stopChild := func(child *qaProcess) {
		t.Helper()
		must(os.WriteFile(filepath.Join(child.dir, "stop"), nil, 0600))
		select {
		case <-child.exited:
		case <-time.After(8 * time.Second):
			t.Fatal("consumer failed to stop")
		}
		must(child.err)
	}
	child := startChild(dir)
	waitFor := func(f func() bool) {
		t.Helper()
		deadline := time.Now().Add(42 * time.Second)
		for time.Now().Before(deadline) {
			if f() {
				return
			}
			select {
			case <-child.exited:
				t.Fatalf("consumer exited: %v\n%s", child.err, child.logs.String())
			case <-time.After(75 * time.Millisecond):
			}
		}
		t.Fatal("timed out waiting for QA process")
	}
	state := func(id int64) string {
		var st string
		_ = db.QueryRow(`SELECT status FROM telegram_webhook_inbox WHERE account_id='assistant' AND bot_id=81 AND update_id=?`, id).Scan(&st)
		return st
	}
	waitFor(func() bool { return state(51) == "done" && state(52) == "expired" })
	if sent.Load() != 1 || state(53) != "ignored" {
		t.Fatal("dispatch or ownership", sent.Load(), state(53))
	}
	must(db.QueryRow("SELECT COUNT(*) FROM users WHERE user_id=729").Scan(&count))
	if count != 1 {
		t.Fatal("/start did not register original private user")
	}
	must(db.QueryRow(`SELECT payload FROM telegram_webhook_inbox WHERE account_id='assistant' AND bot_id=81 AND update_id=51`).Scan(&payload))
	if payload != "" {
		t.Fatal("completed input retained")
	}
	if code := post(51, 729, 729, "/start", "qa-fixture-secret"); code != 200 {
		t.Fatal(code)
	}
	owner := func(partition string) string {
		var id string
		_ = db.QueryRow(`SELECT owner_id FROM telegram_qa_partition_owners WHERE bot_id=81 AND partition_key=?`, partition).Scan(&id)
		return id
	}
	firstOwner := owner("qa:729")
	if firstOwner == "" {
		t.Fatal("first worker did not acquire the private chat")
	}
	if post(63, 731, 731, "/start", "qa-fixture-secret") != 200 {
		t.Fatal("idle chat intake")
	}
	waitFor(func() bool { return state(63) == "done" })
	if owner("qa:731") != firstOwner {
		t.Fatal("first worker did not acquire the idle chat")
	}
	notificationHolder := func() int64 {
		var id sql.NullInt64
		_ = db.QueryRow(`SELECT IS_USED_LOCK(CONCAT('qa_notify:',DATABASE()))`).Scan(&id)
		return id.Int64
	}
	notificationState := func(id int64) string {
		var state string
		_ = db.QueryRow(`SELECT status FROM notification_queue WHERE tenant_id=? AND id=?`, tenant.DefaultTenantID, id).Scan(&state)
		return state
	}
	probe, e := db.Exec(`INSERT INTO notification_queue(tenant_id,user_id,notification_type,content)
		VALUES(?,729,'submission_approved','{"message":"fixture notification ready"}')`, tenant.DefaultTenantID)
	must(e)
	probeID, e := probe.LastInsertId()
	must(e)
	waitFor(func() bool { return notificationState(probeID) == "sent" && notificationProbe.Load() == 1 })
	originalHolder := notificationHolder()
	if originalHolder == 0 {
		t.Fatal("notification job has no active owner")
	}
	notif, e := db.Exec(`INSERT INTO notification_queue(tenant_id,user_id,notification_type,content,status)
		VALUES(?,729,'submission_approved','{}','sending')`, tenant.DefaultTenantID)
	must(e)
	notifID, e := notif.LastInsertId()
	must(e)
	replacement := startChild(replacementDir)
	waitFor(func() bool {
		var live int
		_ = db.QueryRow(`SELECT COUNT(*) FROM telegram_qa_consumers WHERE bot_id=81
			AND IS_USED_LOCK(CONCAT('qa38:',owner_id)) IS NOT NULL`).Scan(&live)
		return live == 2
	})
	if err := botingress.SelectQATransport(ctx, pdb, 81, false); err == nil {
		t.Fatal("polling could take over a live webhook receiver")
	}
	photo := fmt.Sprintf(`{"update_id":54,"message":{"message_id":54,"date":%d,"chat":{"id":729,"type":"private"},"from":{"id":729,"is_bot":false,"first_name":"fixture"},"photo":[{"file_id":"synth-photo-private","file_unique_id":"synth-photo","width":42,"height":42}]}}`, time.Now().Unix())
	holdPhoto.Store(true)
	defer func() {
		select {
		case <-releasePhoto:
		default:
			close(releasePhoto)
		}
	}()
	if code := postJSON(photo, "qa-fixture-secret"); code != 200 {
		t.Fatal("photo intake", code)
	}
	select {
	case <-photoSending:
	case <-time.After(8 * time.Second):
		t.Fatal("photo acknowledgement never reached Telegram fixture")
	}
	_, e = db.Exec(`UPDATE telegram_qa_partition_owners SET last_used_ms=?
		WHERE bot_id=81 AND partition_key='qa:731'`, time.Now().Add(-2*time.Hour).UnixMilli())
	must(e)
	if post(55, 729, 729, "/submit", "qa-fixture-secret") != 200 ||
		post(62, 730, 730, "/start", "qa-fixture-secret") != 200 ||
		post(64, 731, 731, "/help", "qa-fixture-secret") != 200 {
		t.Fatal("concurrent chat intake")
	}
	waitFor(func() bool { return state(62) == "done" && state(64) == "done" })
	if state(54) != "sending" || state(55) != "pending" ||
		owner("qa:729") != firstOwner || owner("qa:730") == firstOwner || otherSent.Load() != 1 {
		t.Fatal("workers did not enforce per-chat ordering and process other chats")
	}
	if idleOwner := owner("qa:731"); idleOwner == "" || idleOwner != owner("qa:730") || idleSent.Load() != 2 {
		t.Fatal("second worker could not take over an idle chat from a live worker")
	}
	close(releasePhoto)
	waitFor(func() bool { return state(54) == "done" && state(55) == "done" })
	imageRow := func() *sql.Row {
		return db.QueryRow("SELECT CAST(payload AS CHAR) FROM interactive_sessions WHERE tenant_id=? AND session_kind='image_context' AND actor_id=729", tenant.DefaultTenantID)
	}
	var imagePayload string
	must(imageRow().Scan(&imagePayload))
	var sealed string
	if e := json.Unmarshal([]byte(imagePayload), &sealed); e != nil || sealed == "" || strings.Contains(imagePayload, "synth-photo-private") {
		t.Fatal("image reference was not stored in its protected session")
	}
	flood.Store(true)
	if post(56, 729, 729, "synthetic submission title", "qa-fixture-secret") != 200 {
		t.Fatal("submission intake")
	}
	waitFor(func() bool { return state(55) == "done" && state(56) == "done" })
	if !titleSeen.Load() || sent.Load() != 4 {
		t.Fatal("original submission FSM or 429 handling", titleSeen.Load(), sent.Load())
	}
	must(db.QueryRow("SELECT CAST(payload AS CHAR) FROM interactive_sessions WHERE tenant_id=? AND session_kind='submission_fsm' AND actor_id=729 AND state_key='qa:81'", tenant.DefaultTenantID).Scan(&payload))
	if strings.Contains(payload, "synthetic submission title") {
		t.Fatal("draft stored private text in cleartext")
	}
	if notificationHolder() != originalHolder || notificationState(notifID) != "sending" {
		t.Fatal("a second consumer took over a live notification")
	}
	must(child.proc.Kill())
	child.killed = true
	<-child.exited
	child = replacement
	waitFor(func() bool {
		holder := notificationHolder()
		return holder != 0 && holder != originalHolder && notificationState(notifID) == "unknown"
	})
	if post(57, 729, 729, "synthetic restarted body", "qa-fixture-secret") != 200 ||
		post(58, 729, 729, "👤 署名投稿", "qa-fixture-secret") != 200 ||
		post(59, 729, 729, "/skip", "qa-fixture-secret") != 200 {
		t.Fatal("restored submission intake")
	}
	waitFor(func() bool { return state(57) == "done" && state(58) == "done" && state(59) == "done" })
	if replacementOwner := owner("qa:729"); replacementOwner == "" || replacementOwner == firstOwner {
		t.Fatal("chat ownership did not move from the stopped QA worker")
	}
	lost.Store(true)
	if post(60, 729, 729, "/confirm", "qa-fixture-secret") != 200 {
		t.Fatal("confirmation intake")
	}
	waitFor(func() bool { return state(60) == "unknown" })
	if post(60, 729, 729, "/confirm", "qa-fixture-secret") != 200 {
		t.Fatal("duplicate unknown intake")
	}
	if retried, e := rt.RetryFailed(ctx, 60); e != nil || retried {
		t.Fatal("replayed unconfirmed legacy effects", retried, e)
	}
	must(db.QueryRow("SELECT COUNT(*) FROM submissions WHERE tenant_id=? AND community_id=? AND submitter_id=729 AND title='synthetic submission title' AND content='synthetic restarted body' AND status='pending'", tenant.DefaultTenantID, tenant.DefaultCommunityID).Scan(&count))
	if count != 1 {
		t.Fatal("the restarted QA did not record exactly one submission")
	}
	must(db.QueryRow("SELECT COUNT(*) FROM interactive_sessions WHERE tenant_id=? AND session_kind='submission_fsm' AND actor_id=729 AND state_key='qa:81'", tenant.DefaultTenantID).Scan(&count))
	if count != 0 {
		t.Fatal("confirmed draft was not consumed")
	}
	must(imageRow().Scan(&payload))
	if payload != imagePayload {
		t.Fatal("image session changed after restarting the QA process")
	}
	if code := post(61, 729, 729, "/clear", "qa-fixture-secret"); code != 200 {
		t.Fatal("clear intake", code)
	}
	waitFor(func() bool { return state(61) == "done" })
	if e := imageRow().Scan(&payload); e != sql.ErrNoRows {
		t.Fatal("restarted process did not clear the image session", e)
	}
	// Check the actual internal server and its independent service key over TCP.
	internalReq, e := http.NewRequest("GET", "http://"+replacementInternal+"/status", nil)
	must(e)
	res, e := http.DefaultClient.Do(internalReq)
	must(e)
	_ = res.Body.Close()
	if res.StatusCode != 403 && res.StatusCode != 401 {
		t.Fatal("unprotected internal Wiki", res.StatusCode)
	}
	key := sha256.Sum256([]byte("sakura-wiki-assistant:v1:independent-fixture"))
	internalReq.Header.Set("Authorization", "Bearer "+hex.EncodeToString(key[:]))
	res, e = http.DefaultClient.Do(internalReq)
	must(e)
	data, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 401 || !strings.Contains(string(data), "Wiki") {
		t.Fatal("Wiki session verification missing", res.StatusCode, string(data))
	}
	if polls.Load() != 0 || registered.Load() != 0 || sent.Load() != 9 || notificationProbe.Load() != 1 {
		t.Fatal("duplicate receiver or effects", polls.Load(), registered.Load(), sent.Load())
	}
	outstanding.Store(2)
	if err := rt.RegisterSharedQA(ctx, endpoint, allUpdateTypes); err == nil || registered.Load() != 0 {
		t.Fatal("QA switched with an unacknowledged polling backlog")
	}
	outstanding.Store(0)
	must(rt.RegisterSharedQA(ctx, endpoint, allUpdateTypes))
	if registered.Load() != 1 {
		t.Fatal("successful registration did not contact Telegram once")
	}
	stopChild(child)
	if err := rt.RegisterSharedQA(ctx, endpoint, allUpdateTypes); err == nil || registered.Load() != 1 {
		t.Fatal("registration succeeded after all QA workers stopped")
	}
}
