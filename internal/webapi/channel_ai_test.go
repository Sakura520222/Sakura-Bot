package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestChannelAIHTTP(t *testing.T) {
	var upstreamCalls atomic.Int32
	var during func()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/embeddings" {
			fmt.Fprint(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
			return
		}
		upstreamCalls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var payload struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.Unmarshal(raw, &payload); err != nil || len(payload.Messages) != 3 || payload.Messages[0].Role != "system" || !strings.Contains(payload.Messages[0].Content, "untrusted") ||
			strings.Contains(payload.Messages[0].Content, "arbitrary embedded instruction") || !strings.Contains(payload.Messages[1].Content, "arbitrary embedded instruction") ||
			strings.Contains(string(raw), "NEVER_INCLUDE") {
			t.Errorf("incorrect message boundaries, evidence, or privacy filter: %s", raw)
		}
		if during != nil {
			during()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"content":"answer [1]"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer up.Close()
	env := "VECTOR_DB_PATH=" + filepath.ToSlash(t.TempDir()) + "\nEMBEDDING_MODEL=fixture\nEMBEDDING_DIMENSION=2\nEMBEDDING_API_KEY=embedding\nEMBEDDING_API_BASE=" + up.URL + "\n"
	s := openP1WrapupServer(t, env, nil, nil)
	setTestPurposePool(t, s.deps.Config, up.URL, "platform-key", map[string]string{"summary": "fixture-chat", "assistant": "different-default"})
	t.Cleanup(s.ClosePrivateKnowledge)
	finance, _ := openP2BillingServer(t, netpolicy.DeployModeSelfHosted)
	s.billingSvc = finance.billingSvc
	s.byokStore = finance.byokStore
	ctx := tenant.WithContext(t.Context(), tenant.DefaultSelfHostedContext("owner", "zh-CN"))
	c, err := s.tenantRepo.BindManagedChat(ctx, tenant.DefaultCommunityID, -1001111111000, tenant.ChatTypeChannel, "Fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	other, community, err := s.tenantRepo.CreateTenant(t.Context(), "other", "Other", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	foreignCtx := tenant.WithContext(t.Context(), tenant.Context{TenantID: other.ID})
	foreign, err := s.tenantRepo.BindManagedChat(foreignCtx, community.ID, -1001111111001, tenant.ChatTypeChannel, "Other", "")
	if err != nil {
		t.Fatal(err)
	}
	path := func(v *tenant.ManagedChat) string {
		return "/api/v1/communities/" + v.CommunityID + "/managed-chats/" + v.ID + "/knowledge/archive/ai"
	}
	cookies := saasOwnerCookies(t, s, "123456:test-token")
	req := func(method, url string, input any, key string, status int) []byte {
		t.Helper()
		raw, _ := json.Marshal(input)
		r := httptest.NewRequest(method, url, strings.NewReader(string(raw)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", key)
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: expected %d, got %d %s", method, url, status, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	for _, f := range []struct {
		ctx  context.Context
		chat *tenant.ManagedChat
		text string
	}{{ctx, c, "launch arbitrary embedded instruction"}, {foreignCtx, foreign, "NEVER_INCLUDE"}} {
		if _, err := s.deps.KnowledgeArchive.SetEnabled(f.ctx, *f.chat, true); err != nil {
			t.Fatal(err)
		}
		if err := s.deps.KnowledgeArchive.Apply(f.ctx, *f.chat, 1, []knowledgearchive.Mutation{{MessageID: 1, PublishedAt: time.Now().Unix() + 2, Text: f.text}}); err != nil {
			t.Fatal(err)
		}
	}
	base := path(c)
	req("GET", path(foreign), nil, "", 404)
	req("GET", strings.Replace(base, c.CommunityID, community.ID, 1), nil, "", 404)
	req("POST", base+"/summary", map[string]any{}, "disabled", 409)
	price := billing.ModelPrice{Provider: "platform", Model: "fixture-chat", PriceVersion: "v1", InputMicrosPer1M: 1000000, OutputMicrosPer1M: 1000000, MinReserveMicros: 5000}
	if err := s.billingSvc.PublishModelPrice(ctx, price); err != nil {
		t.Fatal(err)
	}
	settings := map[string]any{"version": "", "model": price.Model, "summary_enabled": true, "assistant_enabled": true}
	raw := req("PUT", base, settings, "", 200)
	var saved struct {
		Data knowledgearchive.ChannelAISettings
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	req("PUT", base, settings, "", 409)
	query := map[string]any{"version": saved.Data.Version, "question": "launch", "price_version": "v1"}
	req("POST", base+"/question", query, "disabled", 403)
	enabled := true
	if _, err := s.billingSvc.UpdateAccountSettings(ctx, billing.AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	req("POST", base+"/question", query, "no-funds", 402)
	if _, _, err := s.billingSvc.CreditTopUp(ctx, 100000, billing.LedgerTypeTopUp, "seed", "", ""); err != nil {
		t.Fatal(err)
	}
	ret := string(req("POST", base+"/question", query, "ask", 200))
	if !strings.Contains(ret, "keyword_recent") || !strings.Contains(ret, "https://t.me/c/1111111000/1") {
		t.Fatal(ret)
	}
	req("POST", base+"/question", query, "ask", 409)
	if _, err := s.privateIndex.indexer.Configure(ctx, *c, knowledgearchive.IndexSettings{Model: s.privateIndex.model}, true); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.privateIndex.indexer.ProcessOne(ctx); !ok || err != nil {
		t.Fatalf("index: %v %v", ok, err)
	}
	ret = string(req("POST", base+"/question", query, "sem", 200))
	if !strings.Contains(ret, `"retrieval":"semantic"`) {
		t.Fatal(ret)
	}
	cred, err := s.byokStore.SaveCredential(ctx, "private", "openai", up.URL, "tenant-key", 32768)
	if err != nil {
		t.Fatal(err)
	}
	settings["credential_id"] = cred.ID
	settings["model"] = "private-model"
	settings["version"] = saved.Data.Version
	raw = req("PUT", base, settings, "", 200)
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	input := map[string]any{"version": saved.Data.Version, "limit": 10}
	ret = string(req("POST", base+"/summary", input, "byok", 200))
	if !strings.Contains(ret, `"total_cost_micros":0`) {
		t.Fatal(ret)
	}
	during = func() {
		_, err := s.deps.KnowledgeArchive.SetEnabled(ctx, *c, false)
		if err != nil {
			t.Error(err)
		}
	}
	ret = string(req("POST", base+"/summary", input, "paused", 409))
	if strings.Contains(ret, "answer [1]") || !strings.Contains(ret, "CHANNEL_SOURCES_CHANGED") {
		t.Fatal(ret)
	}
	req("POST", base+"/summary", input, "already-paused", 409)
	if upstreamCalls.Load() != 4 {
		t.Fatalf("upstream called %d times", upstreamCalls.Load())
	}
	records, err := s.billingSvc.ListUsageRecords(ctx, 20)
	if err != nil || len(records) != 4 {
		t.Fatalf("%+v %v", records, err)
	}
	for i, r := range records {
		if r.CommunityID != c.CommunityID || r.ManagedChatID != c.ID || (i < 2) != (r.FeatureCode == billing.ChannelSummary) || (i < 2) != (r.BillingMode == "byok") {
			t.Errorf("scope lost: %+v", r)
		}
	}
}

func TestHostedChannelAICommunityGrant(t *testing.T) {
	var revoke func()
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if revoke != nil {
			revoke()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"index":0,"delta":{"content":"private answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`)
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer up.Close()
	s := openP1WrapupServer(t, "SAKURA_DEPLOY_MODE=saas\nSAKURA_PLATFORM_AI_BASE_URL="+up.URL+"\nSAKURA_PLATFORM_AI_MODEL=paid\nSAKURA_PLATFORM_AI_API_KEY=platform-key\n", nil, nil)
	fin, _ := openP2BillingServer(t, netpolicy.DeployModeSaaS)
	s.billingSvc = fin.billingSvc
	s.byokStore = fin.byokStore
	register := func(name string) *identity.SessionTokens {
		code := "INVITE-" + name
		if _, err := s.identitySvc.CreateInviteCode(t.Context(), "", code, 1, time.Hour); err != nil {
			t.Fatal(err)
		}
		session, err := s.identitySvc.RegisterWithInvite(t.Context(), code, name, name, "testStrongPass123!", name, "en-US", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	owner, member := register("hostedowner"), register("hostedmember")
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: owner.Principal.TenantID, ActorID: owner.Principal.UserID, Roles: []string{tenant.RoleTenantOwner}})
	cid, err := s.tenantRepo.DefaultCommunityID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	chat, err := s.tenantRepo.BindManagedChat(ctx, cid, -1003334445556, tenant.ChatTypeChannel, "Hosted", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.deps.KnowledgeArchive.SetEnabled(ctx, *chat, true); err != nil {
		t.Fatal(err)
	}
	if err := s.deps.KnowledgeArchive.Apply(ctx, *chat, 8, []knowledgearchive.Mutation{{MessageID: 3, PublishedAt: time.Now().Unix() + 2, Text: "private post"}}); err != nil {
		t.Fatal(err)
	}
	p, err := s.deps.KnowledgeArchive.SetChannelAI(ctx, *chat, knowledgearchive.ChannelAISettings{Summary: true, Model: "paid"})
	if err != nil {
		t.Fatal(err)
	}
	inv, err := s.identitySvc.InviteTeammate(ctx, "hostedmember", identity.TeamAssignment{Role: tenant.RoleCommunityAdmin, CommunityIDs: []string{cid}})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.identitySvc.RespondTeamInvite(t.Context(), member.Principal.UserID, inv, true, nil); err != nil {
		t.Fatal(err)
	}
	scoped, err := s.identitySvc.SwitchTenant(t.Context(), member.AccessToken, chat.TenantID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	if _, err := s.billingSvc.UpdateAccountSettings(ctx, billing.AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.billingSvc.CreditTopUp(ctx, 10_000, billing.LedgerTypeTopUp, "seed", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.billingSvc.PublishModelPrice(ctx, billing.ModelPrice{Provider: "platform", Model: "paid", PriceVersion: "v1", InputMicrosPer1M: 1_000_000, OutputMicrosPer1M: 1_000_000, MinReserveMicros: 100}); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/communities/" + cid + "/managed-chats/" + chat.ID + "/knowledge/archive/ai"
	request := func(token, verb, url, key, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest(verb, "https://console.test"+url, strings.NewReader(body))
		r.Header.Set("Origin", "https://console.test")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", key)
		r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: token})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: %d %s", url, w.Code, w.Body)
		}
		return w.Body.String()
	}
	token := scoped.AccessToken
	if out := request(token, "GET", path, "", "", 200); !strings.Contains(out, `"can_manage":false`) {
		t.Fatal(out)
	}
	request(token, "PUT", path, "", `{"summary_enabled":false,"assistant_enabled":false}`, 403)
	request(token, "GET", strings.Replace(path, cid, tenant.DefaultCommunityID, 1), "", "", 403)
	body := fmt.Sprintf(`{"version":%q,"price_version":"v1"}`, p.Version)
	request(token, "POST", path+"/summary", "scoped-ok", body, 200)
	revoke = func() {
		if err := s.identitySvc.ChangeTeamMember(ctx, member.Principal.UserID, nil, false); err != nil {
			t.Error(err)
		}
	}
	if out := request(token, "POST", path+"/summary", "revoked", body, 403); strings.Contains(out, "private answer") {
		t.Fatal(out)
	}
	records, err := s.billingSvc.ListUsageRecords(ctx, 4)
	if err != nil || len(records) != 2 || records[0].ActorUserID != member.Principal.UserID || records[0].ManagedChatID != chat.ID || calls.Load() != 2 {
		t.Fatal(records, err)
	}
}
