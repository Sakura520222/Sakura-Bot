package webapi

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
	"sync/atomic"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/agentruntime"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestTenantAgentHTTPWithBilling(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Tools    []json.RawMessage
			Messages []struct {
				Role    string
				Content *string
			}
		}
		if json.Unmarshal(raw, &req) != nil || len(req.Tools) != 5 || strings.Contains(string(raw), `"max_tokens"`) || r.Header.Get("Authorization") != "Bearer synthetic-agent" {
			t.Error("incorrect model dispatch")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"create_draft","arguments":"{\"title\":\"News\",\"body\":\"Unpublished\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":4}}`)
		} else {
			if len(req.Messages) < 5 || req.Messages[len(req.Messages)-1].Role != "tool" || !strings.Contains(*req.Messages[len(req.Messages)-1].Content, "untrusted_tool_result") {
				t.Error("missing scoped tool result")
			}
			fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"content":"Draft saved"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":4}}`)
		}
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer up.Close()
	var raw *sql.DB
	s, _ := openP2BillingServer(t, netpolicy.DeployModeSaaS, func(db *sql.DB) {
		raw = db
		ddl, err := os.ReadFile(filepath.Join("..", "platform", "agentruntime", "testdata", "sqlite.sql"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`CREATE TABLE communities(id TEXT PRIMARY KEY,tenant_id TEXT);CREATE TABLE managed_chats(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,title TEXT,chat_type TEXT,enabled BOOLEAN);
			CREATE TABLE team_community_grants(tenant_id TEXT,user_id TEXT,community_id TEXT,role TEXT);
			CREATE TABLE workflow_asset_tags(tenant_id TEXT,asset_id TEXT,label TEXT,PRIMARY KEY(tenant_id,asset_id,label));` + string(ddl))
		if err != nil {
			t.Fatal(err)
		}
	})
	s.deps.Config = newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nTELEGRAM_BOT_TOKEN=123456:tok\nSESSION_SIGNING_KEY=p2-sign\n")
	setTestPurposePool(t, s.deps.Config, up.URL, "synthetic-agent", map[string]string{"assistant": "fixture", "summary": "not-agent"})
	s.deps.Agents = agentruntime.New(database.NewPlatformDB(raw), database.DialectSQLite, agentPlanner(s.deps.Config, s.billingSvc, s.byokStore))
	tid, cid, asset, uid := database.NewUUIDv7Hex(), database.NewUUIDv7Hex(), database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
	must := func(q string, args ...any) {
		if _, err := raw.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	must(`INSERT INTO tenants(id,slug,name,status,default_locale,timezone,created_at,updated_at) VALUES(?,'tenant','Tenant','active','en-US','UTC','2026-01-01','2026-01-01')`, tid)
	must(`INSERT INTO communities(id,tenant_id) VALUES(?,?)`, cid, tid)
	must(`INSERT INTO managed_chats(id,tenant_id,community_id,title,chat_type,enabled) VALUES(?,?,?,'Channel','channel',TRUE)`, asset, tid, cid)
	must(`INSERT INTO platform_users(id,username,display_name,status,locale,timezone,is_platform_owner,mfa_enabled,created_at,updated_at) VALUES(?,'operator','User','active','en-US','UTC',FALSE,FALSE,'2026-01-01','2026-01-01')`, uid)
	must(`INSERT INTO tenant_members(tenant_id,user_id,role,status,created_at,updated_at) VALUES(?,?,'tenant_owner','active','2026-01-01','2026-01-01')`, tid, uid)
	session, err := s.identitySvc.IssueSessionForPrincipal(t.Context(), identity.Principal{UserID: uid, TenantID: tid, Username: "operator", Roles: []string{tenant.RoleTenantOwner}}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := tenant.WithContext(context.Background(), tenant.Context{TenantID: tid, CommunityID: cid, ActorID: uid})
	if err := s.billingSvc.PublishModelPrice(ctx, billing.ModelPrice{Provider: "platform", Model: "fixture", PriceVersion: "v1", InputMicrosPer1M: 1_000_000, OutputMicrosPer1M: 1_000_000, MinReserveMicros: 100}); err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/communities/" + cid + "/agent"
	call := func(verb, path string, body any, status int) []byte {
		t.Helper()
		encoded, _ := json.Marshal(body)
		req := httptest.NewRequest(verb, "https://example.test"+path, strings.NewReader(string(encoded)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://example.test")
		req.Header.Set("Idempotency-Key", "fixture-request")
		req.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: session.AccessToken})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", verb, path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	call("GET", strings.Replace(base, cid, database.NewUUIDv7Hex(), 1), nil, 403)
	call("GET", base, nil, 200)
	call("PUT", base+"/policy", map[string]any{"version": 0, "enabled": true, "model": "fixture", "max_steps": 4, "timeout_seconds": 90}, 200)
	body := map[string]any{"asset_id": asset, "version": 1, "price_version": "v1", "instruction": "Prepare a draft"}
	call("POST", base+"/runs", body, 403)
	on := true
	if _, err = s.billingSvc.UpdateAccountSettings(ctx, billing.AccountSettingsPatch{AIEnabled: &on}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.billingSvc.CreditTopUp(ctx, 2000, billing.LedgerTypeTopUp, "seed", "", ""); err != nil {
		t.Fatal(err)
	}
	var started struct{ Data struct{ ID string } }
	if err = json.Unmarshal(call("POST", base+"/runs", body, 202), &started); err != nil {
		t.Fatal(err)
	}
	call("POST", base+"/runs", body, 202)
	if calls.Load() != 0 {
		t.Fatal("model invoked before worker")
	}
	for range 3 {
		if ok, err := s.deps.Agents.ProcessOne(t.Context()); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	var result struct{ Data agentruntime.Detail }
	if err = json.Unmarshal(call("GET", base+"/runs/"+started.Data.ID, nil, 200), &result); err != nil {
		t.Fatal(err)
	}
	if result.Data.Run.Result != "Draft saved" || len(result.Data.Steps) != 2 || calls.Load() != 2 {
		t.Fatal(result.Data)
	}
	for _, step := range result.Data.Steps {
		if step.Input != 9 || step.Completion != 4 || step.Cost != 13 || step.UsageID == "" {
			t.Fatal(step)
		}
	}
	records, err := s.billingSvc.ListUsageRecords(ctx, 10)
	if err != nil || len(records) != 2 {
		t.Fatal(records, err)
	}
	for _, u := range records {
		if u.FeatureCode != "agent_step" || u.ManagedChatID != asset || u.CommunityID != cid || u.ActorUserID != uid {
			t.Fatal(u)
		}
	}
	if _, err = s.deps.Agents.ProcessOne(t.Context()); err != nil {
		t.Fatal(err)
	}
}
