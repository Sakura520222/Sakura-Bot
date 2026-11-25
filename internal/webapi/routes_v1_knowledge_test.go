// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestManagedChatPrivateKnowledgeLifecycle(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" || r.Header.Get("Authorization") != "Bearer test-embed" {
			t.Error("unexpected embedding request")
		}
		var data struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data.Model != "fixture-model" || len(data.Input) != 1 {
			t.Error("invalid embedding request")
		}
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
	}))
	defer upstream.Close()
	dir := filepath.ToSlash(t.TempDir())
	server := openP1WrapupServer(t, "VECTOR_DB_PATH="+dir+"\nEMBEDDING_MODEL=fixture-model\nEMBEDDING_DIMENSION=2\nEMBEDDING_API_KEY=test-embed\nEMBEDDING_API_BASE="+upstream.URL+"\n", nil, nil)
	t.Cleanup(server.ClosePrivateKnowledge)
	cookies := saasOwnerCookies(t, server, "123456:test-token")
	ctx := tenant.WithContext(t.Context(), tenant.DefaultSelfHostedContext("admin", "zh-CN"))
	chat, err := server.tenantRepo.BindManagedChat(ctx, tenant.DefaultCommunityID, -1001111111000, tenant.ChatTypeChannel, "Test channel", "")
	if err != nil {
		t.Fatal(err)
	}
	otherTenant, otherCommunity, err := server.tenantRepo.CreateTenant(t.Context(), "other", "Other", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	otherCtx := tenant.WithContext(t.Context(), tenant.Context{TenantID: otherTenant.ID})
	otherChat, err := server.tenantRepo.BindManagedChat(otherCtx, otherCommunity.ID, -1002222222000, tenant.ChatTypeChannel, "Other channel", "")
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/communities/" + chat.CommunityID + "/managed-chats/" + chat.ID
	knowledge := path + "/knowledge"
	request := func(method, url, body string, signedIn bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if signedIn {
			for _, cookie := range cookies {
				req.AddCookie(cookie)
			}
		}
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}
	expect := func(method, url, body string, signedIn bool, status int, snippet string) {
		t.Helper()
		rec := request(method, url, body, signedIn)
		if rec.Code != status || !strings.Contains(rec.Body.String(), snippet) {
			t.Fatalf("%s %s: %d %s", method, url, rec.Code, rec.Body.String())
		}
	}
	search := `{"model":"fixture-model","vector":[1,0]}`
	expect(http.MethodPost, knowledge+"/search", search, false, 401, "UNAUTHORIZED")
	expect(http.MethodGet, knowledge, "", true, 200, `"dimension":2`)
	expect(http.MethodPost, knowledge+"/search", search, true, 200, `"items":[]`)
	expect(http.MethodPut, knowledge+"/vectors", `{"model":"other","points":[{"id":"one","text":"document","vector":[1,0]}]}`,
		true, 400, "KNOWLEDGE_MODEL_MISMATCH")
	expect(http.MethodPut, knowledge+"/vectors", `{"model":"fixture-model","tenant_id":"other","points":[]}`,
		true, 400, "INVALID_JSON")
	expect(http.MethodPut, knowledge+"/vectors", `{"model":"fixture-model","points":[{"id":"one","text":"private document","vector":[1,0]}]}`,
		true, 200, `"written":1`)
	expect(http.MethodPost, knowledge+"/search", search, true, 200, `"text":"private document"`)

	otherKnowledge := "/api/v1/communities/" + otherCommunity.ID + "/managed-chats/" + otherChat.ID + "/knowledge"
	expect(http.MethodPost, otherKnowledge+"/search", search, true, 404, "MANAGED_CHAT_NOT_FOUND")
	expect(http.MethodPost, strings.Replace(knowledge, tenant.DefaultCommunityID, otherCommunity.ID, 1)+"/search", search,
		true, 404, "MANAGED_CHAT_NOT_FOUND")
	expect(http.MethodDelete, knowledge+"/vectors", `{"model":"fixture-model","ids":["one"]}`, true, 200, `"code":"OK"`)
	expect(http.MethodPost, knowledge+"/search", search, true, 200, `"items":[]`)

	expect(http.MethodGet, knowledge+"/archive", "", true, 200, `"enabled":false`)
	expect(http.MethodGet, knowledge+"/sources", "", false, 401, "UNAUTHORIZED")
	expect(http.MethodPut, knowledge+"/archive", `{}`, true, 400, "INVALID_JSON")
	expect(http.MethodPut, knowledge+"/archive", `{"enabled":true}`, true, 200, `"enabled":true`)
	if err := server.deps.KnowledgeArchive.Apply(ctx, *chat, 17, []knowledgearchive.Mutation{{
		MessageID: 5, PublishedAt: time.Now().Unix(), Text: "archived channel post",
	}}); err != nil {
		t.Fatal(err)
	}
	expect(http.MethodGet, knowledge+"/sources", "", true, 200, `"text":"archived channel post"`)
	expect(http.MethodGet, knowledge+"/sources?after_revision=1", "", true, 400, "INVALID_ARCHIVE_QUERY")
	expect(http.MethodGet, knowledge+"/sources?after_revision=1&after_message_id=5", "", true, 200, `"items":[]`)
	expect(http.MethodGet, otherKnowledge+"/sources", "", true, 404, "MANAGED_CHAT_NOT_FOUND")
	expect(http.MethodGet, knowledge+"/archive/index", "", true, 200, `"allow_default":true`)
	expect(http.MethodPost, knowledge+"/archive/search", `{"query":"hello"}`, true, 409, "ARCHIVE_INDEX_DISABLED")
	expect(http.MethodPut, knowledge+"/archive/index", `{"enabled":true}`, true, 200, `"enabled":true`)
	if worked, err := server.privateIndex.indexer.ProcessOne(t.Context()); !worked || err != nil {
		t.Fatalf("index worker: %v %v", worked, err)
	}
	expect(http.MethodPost, knowledge+"/archive/search", `{"query":"hello"}`, true, 200, `"text":"archived channel post"`)
	expect(http.MethodPost, otherKnowledge+"/archive/search", `{"query":"hello"}`, true, 404, "MANAGED_CHAT_NOT_FOUND")
	expect(http.MethodPut, knowledge+"/archive/index", `{"enabled":false}`, true, 200, `"enabled":false`)
	expect(http.MethodPost, knowledge+"/archive/search", `{"query":"hello"}`, true, 409, "ARCHIVE_INDEX_DISABLED")
	expect(http.MethodDelete, path, "", true, 200, `"code":"OK"`)
	expect(http.MethodPost, knowledge+"/search", search, true, 404, "MANAGED_CHAT_NOT_FOUND")
	expect(http.MethodGet, knowledge+"/sources", "", true, 404, "MANAGED_CHAT_NOT_FOUND")
}

func TestPrivateKnowledgeSelectsDeploymentBackend(t *testing.T) {
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n")
	if index, err := newPrivateKnowledge(cfg); err != nil || index != nil {
		t.Fatal("SaaS private knowledge must require Qdrant")
	}
	cfg = newTestConfigWithEnv(t, "SAKURA_MULTI_REPLICA=true\n")
	if index, err := newPrivateKnowledge(cfg); err != nil || index != nil {
		t.Fatal("multi-replica private knowledge must require Qdrant")
	}
	cfg = newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nQDRANT_URL=not-a-service\n")
	if index, err := newPrivateKnowledge(cfg); err == nil || index != nil {
		t.Fatal("invalid Qdrant configuration should be reported")
	}
	cfg = newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nQDRANT_URL=http://127.0.0.1:6333\n")
	index, err := newPrivateKnowledge(cfg)
	if err != nil || index == nil || index.backend != "qdrant" {
		t.Fatalf("configured SaaS index did not select Qdrant: %v", err)
	}
}
