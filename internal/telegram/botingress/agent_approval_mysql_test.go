// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/agentruntime"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type agentApprovalFixtureTransport func(*http.Request) (*http.Response, error)

func (f agentApprovalFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestMySQLAgentTelegramApprovalWebhook(t *testing.T) {
	withMySQLIngress(t, exerciseAgentTelegramApprovalWebhook)
}

func exerciseAgentTelegramApprovalWebhook(t *testing.T, raw *sql.DB, dialect database.Dialect) {
	t.Helper()
	ctx := t.Context()
	const (
		botID          = 123
		telegramUser   = 55
		acceptedUpdate = 102
		staleUpdate    = 104
		secret         = "fixture-agent-webhook-secret"
		endpoint       = "https://console.example/webhooks/telegram/bot/main"
	)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := raw.ExecContext(ctx, query, args...)
		must(err)
	}
	checkCount := func(want int, query string, args ...any) {
		t.Helper()
		var got int
		must(raw.QueryRowContext(ctx, query, args...).Scan(&got))
		if got != want {
			t.Fatalf("count = %d, want %d for %s", got, want, query)
		}
	}
	platform := database.NewPlatformDB(raw)
	repo := tenantstore.NewRepository(platform)
	workspace, community, err := repo.CreateTenant(ctx, "agent-webhook", "Agent webhook fixture", "en-US", "UTC")
	must(err)
	newActor := func(role string) string {
		t.Helper()
		id := database.NewUUIDv7Hex()
		exec(`INSERT INTO platform_users(id,username,display_name) VALUES(?,?,'Agent fixture')`, id, id)
		exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')`, workspace.ID, id, role)
		return id
	}
	owner := newActor(tenant.RoleTenantOwner)
	reviewer := newActor(tenant.RoleTenantAdmin)
	replacement := newActor(tenant.RoleTenantAdmin)
	ownerCtx := tenant.WithContext(ctx, tenant.Context{TenantID: workspace.ID, CommunityID: community.ID, ActorID: owner})
	identityID := database.NewUUIDv7Hex()
	exec(`INSERT INTO user_identities(id,user_id,provider,subject) VALUES(?,?,'telegram_oidc','55')`, identityID, reviewer)
	asset, err := repo.BindManagedChat(ownerCtx, community.ID, -1000000000261, tenant.ChatTypeChannel, "Agent fixture", "")
	must(err)
	newDraft := func(title string) string {
		t.Helper()
		id := database.NewUUIDv7Hex()
		exec(`INSERT INTO agent_drafts(id,tenant_id,community_id,asset_id,run_id,step_no,title,body,created_at)
			VALUES(?,?,?,?,?,1,?,'synthetic draft',?)`, id, workspace.ID, community.ID, asset.ID, database.NewUUIDv7Hex(), title, time.Now().UnixMilli())
		return id
	}
	target := newDraft("Approved draft")
	untouched := newDraft("Unrelated draft")
	staleTarget := newDraft("Stale approval draft")

	agents := agentruntime.New(platform, dialect, func(ctx context.Context, in agentruntime.PlanInput) (agentruntime.PlanResult, error) {
		if err := in.Authorize(ctx); err != nil {
			return agentruntime.PlanResult{}, err
		}
		if in.Run.Step != 1 {
			return agentruntime.PlanResult{Text: "Finished"}, nil
		}
		return agentruntime.PlanResult{Calls: []llm.ToolCall{{ID: "fixture", Type: "function", Function: llm.FunctionCall{
			Name: "delete_draft", Arguments: fmt.Sprintf(`{"draft_id":%q}`, in.Run.Instruction),
		}}}}, nil
	})
	must(agents.Configure(ownerCtx, community.ID, agentruntime.Policy{Enabled: true, Model: "fixture", MaxSteps: 3, Timeout: 120}))
	agentWork := func() {
		t.Helper()
		if worked, err := agents.ProcessOne(ctx); err != nil || !worked {
			t.Fatalf("Agent worker: worked=%t err=%v", worked, err)
		}
	}

	type preview struct {
		ChatID int64  `json:"chat_id"`
		Text   string `json:"text"`
		Markup struct {
			Keyboard [][]struct {
				Data string `json:"callback_data"`
			} `json:"inline_keyboard"`
		} `json:"reply_markup"`
	}
	var latest preview
	var lastMessageID, acceptedAcks, staleAcks int
	inboxState := func(updateID int) string {
		t.Helper()
		var state string
		must(raw.QueryRowContext(ctx, `SELECT status FROM telegram_webhook_inbox WHERE account_id='main' AND bot_id=? AND update_id=?`,
			botID, updateID).Scan(&state))
		return state
	}
	fake := agentApprovalFixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		var response string
		switch r.URL.Path {
		case "/bot123:fixture/sendMessage":
			if err := json.NewDecoder(r.Body).Decode(&latest); err != nil {
				return nil, err
			}
			lastMessageID++
			response = fmt.Sprintf(`{"ok":true,"result":{"message_id":%d}}`, lastMessageID)
		case "/bot123:fixture/answerCallbackQuery":
			var ack struct {
				ID string `json:"callback_query_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&ack); err != nil {
				return nil, err
			}
			if ack.ID == "accepted-callback" {
				acceptedAcks++
				if state := inboxState(acceptedUpdate); state != "done" {
					t.Errorf("Telegram acknowledgment ran before durable receipt: %s", state)
				}
				return nil, errors.New("fixture Telegram callback transport refused")
			}
			if ack.ID != "stale-callback" {
				t.Errorf("unexpected callback acknowledgment ID %q", ack.ID)
			} else {
				staleAcks++
				if state := inboxState(staleUpdate); state != "rejected" {
					t.Errorf("stale-click acknowledgment ran before durable rejection: %s", state)
				}
			}
			response = `{"ok":true,"result":true}`
		default:
			return nil, fmt.Errorf("unexpected Telegram method: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	must(os.WriteFile(env, []byte("SAKURA_DEPLOY_MODE=saas\nSAKURA_MAIN_TRANSPORT=webhook\nTELEGRAM_BOT_TOKEN=123:fixture\n"+
		"TELEGRAM_WEBHOOK_SECRET="+secret+"\nTELEGRAM_WEBHOOK_PUBLIC_URL="+endpoint+"\n"), 0600))
	cfg := config.New(env, filepath.Join(dir, "config.json"))
	api := tg.NewDirectBotAPI(tg.WithDirectBaseURL("https://telegram.fixture.invalid"), tg.WithDirectHTTPClient(&http.Client{Transport: fake}))
	runtime, err := NewMain(cfg, platform, dialect, api, nil)
	must(err)
	keys, err := crypto.NewKeyRing("fixture", map[string][32]byte{"fixture": {5}})
	must(err)
	original := originalwebhook.New(platform, botID, keys, originalwebhook.Policy{})
	must(original.ActivateNative(ctx, nil))
	must(original.ActivateWebhook(ctx, endpoint, func(context.Context) (originalwebhook.RemoteReceiver, error) {
		return originalwebhook.RemoteReceiver{}, nil
	}))
	runtime.UseOriginalQueue(original)
	runtime.UseAgentApprovals(agents)
	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/telegram/bot/{account_id}", runtime.Handler)

	post := func(body, header string) int {
		t.Helper()
		req := httptest.NewRequest("POST", "/webhooks/telegram/bot/main", strings.NewReader(body))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", header)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		return response.Code
	}
	accept := func(body string) {
		t.Helper()
		if status := post(body, secret); status != http.StatusOK {
			t.Fatalf("authenticated update returned HTTP %d", status)
		}
	}
	inboxWork := func() {
		t.Helper()
		if worked, err := runtime.ProcessOne(ctx); err != nil || !worked {
			t.Fatalf("webhook inbox worker: worked=%t err=%v", worked, err)
		}
	}
	startRun := func(key, draft, title string, updateID int) (string, string) {
		t.Helper()
		run, err := agents.Start(ownerCtx, community.ID, key, agentruntime.StartRequest{
			Asset: asset.ID, Instruction: draft, Version: 1, PriceVersion: "fixture-price",
		})
		must(err)
		agentWork()
		detail, err := agents.Detail(ownerCtx, community.ID, run)
		must(err)
		if detail.Run.State != "approval" || len(detail.Steps) != 1 {
			t.Fatalf("expected one proposed approval: %+v", detail)
		}
		reference := agentruntime.TelegramRef(detail.Run, detail.Steps[0])
		if reference == "" {
			t.Fatal("pending proposal has no Telegram reference")
		}
		start := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":%d,"chat":{"id":%d,"type":"private"},
			"from":{"id":%d},"text":%q}}`, updateID, updateID, time.Now().Unix(), telegramUser, telegramUser, "/start ag_"+reference)
		latest = preview{}
		accept(start)
		inboxWork()
		if latest.ChatID != telegramUser || !strings.Contains(latest.Text, title) || len(latest.Markup.Keyboard) != 1 ||
			len(latest.Markup.Keyboard[0]) != 2 || latest.Markup.Keyboard[0][0].Data != "ag_y_"+reference ||
			latest.Markup.Keyboard[0][1].Data != "ag_n_"+reference {
			t.Fatalf("preview did not deliver the exact proposal and private buttons: %+v", latest)
		}
		return run, latest.Markup.Keyboard[0][0].Data
	}
	callback := func(updateID int, id, data string) string {
		return fmt.Sprintf(`{"update_id":%d,"callback_query":{"id":%q,"data":%q,"from":{"id":%d},
			"message":{"message_id":%d,"date":%d,"chat":{"id":%d,"type":"private"},"from":{"id":%d,"is_bot":true}}}}`,
			updateID, id, data, telegramUser, lastMessageID, time.Now().Unix(), telegramUser, botID)
	}
	checkDraft := func(id string, want int) {
		t.Helper()
		checkCount(want, "SELECT COUNT(*) FROM agent_drafts WHERE tenant_id=? AND id=?", workspace.ID, id)
	}

	run, button := startRun("fixture-accepted-approval", target, "Approved draft", 101)
	valid := callback(acceptedUpdate, "accepted-callback", button)
	if post(valid, "incorrect-secret") == http.StatusOK {
		t.Fatal("incorrect webhook secret was accepted")
	}
	checkCount(0, "SELECT COUNT(*) FROM telegram_webhook_inbox WHERE account_id='main' AND bot_id=? AND update_id=?", botID, acceptedUpdate)
	checkCount(0, "SELECT COUNT(*) FROM original_main_updates WHERE bot_id=? AND update_id=?", botID, acceptedUpdate)
	accept(valid)
	accept(valid)
	exec(`CREATE TRIGGER fixture_reject_agent_receipt BEFORE UPDATE ON telegram_webhook_inbox FOR EACH ROW
		BEGIN
			IF NEW.account_id='main' AND NEW.kind='agent_decision' AND NEW.update_id=102 AND NEW.status='done' THEN
				SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture agent receipt write failed';
			END IF;
		END`)
	inboxWork()
	detail, err := agents.Detail(ownerCtx, community.ID, run)
	must(err)
	if detail.Run.State != "approval" || detail.Steps[0].Decision != "" || acceptedAcks != 0 || inboxState(acceptedUpdate) != "pending" {
		t.Fatalf("failed receipt did not roll back approval: %+v, acknowledgments=%d", detail, acceptedAcks)
	}
	checkDraft(target, 1)
	exec("DROP TRIGGER fixture_reject_agent_receipt")
	exec("UPDATE telegram_webhook_inbox SET available_at=0 WHERE account_id='main' AND bot_id=? AND update_id=?", botID, acceptedUpdate)
	inboxWork()
	if state := inboxState(acceptedUpdate); state != "done" || acceptedAcks != 1 {
		t.Fatalf("inbox: %s, acknowledgments: %d", state, acceptedAcks)
	}
	accept(valid)
	if worked, err := runtime.ProcessOne(ctx); err != nil || worked {
		t.Fatalf("duplicate authenticated receipt ran again: worked=%t err=%v", worked, err)
	}
	agentWork()
	agentWork()
	checkDraft(target, 0)
	checkDraft(untouched, 1)
	checkCount(1, `SELECT COUNT(*) FROM agent_steps WHERE tenant_id=? AND run_id=?
		AND tool_name='delete_draft' AND state='executed' AND decision='approved' AND decided_by=?`, workspace.ID, run, reviewer)

	staleRun, staleButton := startRun("fixture-stale-approval", staleTarget, "Stale approval draft", 103)
	accept(callback(staleUpdate, "stale-callback", staleButton))
	if state := inboxState(staleUpdate); state != "pending" {
		t.Fatalf("callback did not enter MySQL inbox: %s", state)
	}
	// The new binding also belongs to a current administrator. A queued click
	// cannot be reassigned to that user after Telegram authentication changes.
	exec("UPDATE user_identities SET user_id=? WHERE id=?", replacement, identityID)
	inboxWork()
	if state := inboxState(staleUpdate); state != "rejected" || staleAcks != 1 {
		t.Fatalf("stale Telegram identity: inbox=%s, acknowledgments=%d", state, staleAcks)
	}
	checkDraft(staleTarget, 1)
	checkCount(1, "SELECT COUNT(*) FROM agent_steps WHERE tenant_id=? AND run_id=? AND state='approval' AND decision=''", workspace.ID, staleRun)
	checkCount(4, `SELECT COUNT(*) FROM original_main_updates WHERE bot_id=? AND update_id IN (101,102,103,104)
		AND status='ignored' AND body IS NULL`, botID)
}
