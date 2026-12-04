package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/agentruntime"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type mockAgentApproval struct {
	decisions int
	reference string
	db        *database.PlatformDB
}

func (m *mockAgentApproval) TelegramDecision(ctx context.Context, user int64, ref, old string, decision *bool) (agentruntime.TelegramApproval, error) {
	if ref != m.reference || user != 55 || old != "" && old != "platform-user" {
		return agentruntime.TelegramApproval{}, agentruntime.ErrDenied
	}
	if m.decisions > 0 {
		return agentruntime.TelegramApproval{}, agentruntime.ErrConflict
	}
	if decision != nil {
		return agentruntime.TelegramApproval{}, agentruntime.ErrDenied
	}
	return agentruntime.TelegramApproval{TenantID: "billing-tenant", Actor: "platform-user", Tool: "delete_draft", Args: `{"draft_id":"draft"}`, Target: "Draft title"}, nil
}

func (m *mockAgentApproval) TelegramDecisionWithReceipt(ctx context.Context, user int64, ref, old string, approve bool, receipt func(context.Context, *database.TenantTx) error) (agentruntime.TelegramApproval, error) {
	a, err := m.TelegramDecision(ctx, user, ref, old, nil)
	if err != nil {
		return a, err
	}
	if tid, err := tenant.RequireTenantID(ctx); err != nil || tid != a.TenantID || old != a.Actor || !approve {
		return agentruntime.TelegramApproval{}, agentruntime.ErrDenied
	}
	err = m.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		return receipt(ctx, tx)
	})
	if err == nil {
		m.decisions++
	}
	return a, err
}
func TestAgentTelegramApprovalIngress(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "inbox.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(sqliteSchema); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO tenants(id,status) VALUES('billing-tenant','active')`); err != nil {
		t.Fatal(err)
	}
	reference := strings.Repeat("a", 32) + "_2_" + strings.Repeat("b", 16)
	var sends, acks int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/bot123:test/sendMessage":
			if !strings.Contains(string(raw), "ag_y_"+reference) || !strings.Contains(string(raw), "ag_n_"+reference) || !strings.Contains(string(raw), "Draft title") {
				t.Error("buttons or bound target missing")
			}
			sends++
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":20}}`)
		case "/bot123:test/answerCallbackQuery":
			var state, payload, lease string
			if err := db.QueryRowContext(r.Context(), `SELECT status,payload,lease_id FROM telegram_webhook_inbox WHERE
				tenant_id='billing-tenant' AND account_id='main' AND bot_id=123 AND update_id=4`).Scan(&state, &payload, &lease); err != nil ||
				state != "done" || payload != "" || lease != "" {
				t.Errorf("answer attempted before the receipt committed: %q %q %q, %v", state, payload, lease, err)
			}
			acks++
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"ok":false,"description":"fixture callback unavailable"}`)
		default:
			t.Errorf("unexpected mock call %s", r.URL.Path)
		}
	}))
	defer api.Close()
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if err = os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=123:test\nTELEGRAM_WEBHOOK_SECRET=test-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := NewMain(config.New(env, filepath.Join(dir, "config.json")), database.NewPlatformDB(db), database.DialectSQLite, tg.NewDirectBotAPI(tg.WithDirectBaseURL(api.URL)), nil)
	if err != nil {
		t.Fatal(err)
	}
	approval := &mockAgentApproval{reference: reference, db: database.NewPlatformDB(db)}
	r.UseAgentApprovals(approval)
	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/telegram/bot/{account_id}", r.Handler)
	post := func(raw, secret string) int {
		req := httptest.NewRequest("POST", "/webhooks/telegram/bot/main", strings.NewReader(raw))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
		resp := httptest.NewRecorder()
		mux.ServeHTTP(resp, req)
		return resp.Code
	}
	start := fmt.Sprintf(`{"update_id":1,"message":{"chat":{"id":55,"type":"private"},"from":{"id":55},"text":"/start ag_%s"}}`, reference)
	if status := post(start, "wrong"); status == 200 {
		t.Fatal("unauthenticated update accepted")
	}
	if post(start, "test-secret") != 200 {
		t.Fatal("valid deep link rejected")
	}
	if ok, err := r.ProcessOne(t.Context()); err != nil || !ok || sends != 1 {
		t.Fatal(ok, err, sends)
	}
	callback := func(id, from int, channel string) string {
		raw, _ := json.Marshal(map[string]any{"update_id": id, "callback_query": map[string]any{"id": "cb", "data": "ag_y_" + reference, "from": map[string]any{"id": from},
			"message": map[string]any{"chat": map[string]any{"type": channel, "id": from}, "from": map[string]any{"id": 123, "is_bot": true}}}})
		return string(raw)
	}
	for _, bad := range []string{callback(2, 66, "private"), callback(3, 55, "supergroup")} {
		if post(bad, "test-secret") != 200 {
			t.Fatal("invalid update receipt")
		}
	}
	if ok, err := r.ProcessOne(t.Context()); err != nil || ok {
		t.Fatal("untrusted callback queued", ok, err)
	}
	valid := callback(4, 55, "private")
	if post(valid, "test-secret") != 200 {
		t.Fatal("callback rejected")
	}
	if err := r.handleAgentApproval(t.Context(), t.Context(), entry{
		id: 4, tenant: "billing-tenant", partition: "user:55", kind: "agent_decision", lease: "stale",
		body: task{User: 55, AgentRef: reference, AgentActor: "platform-user", AgentChoice: "y", CallbackID: "cb"},
	}); err != nil || acks != 0 || approval.decisions != 0 {
		t.Fatalf("a stale lease applied a decision or attempted an answer: %v, %d, %d", err, acks, approval.decisions)
	}
	if ok, err := r.ProcessOne(t.Context()); err != nil || !ok || acks != 1 || approval.decisions != 1 {
		t.Fatal(ok, err, acks, approval.decisions)
	}
	if post(valid, "test-secret") != 200 {
		t.Fatal("replay receipt")
	}
	if ok, err := r.ProcessOne(t.Context()); err != nil || ok || approval.decisions != 1 {
		t.Fatal("duplicate approval", ok, err)
	}
}
