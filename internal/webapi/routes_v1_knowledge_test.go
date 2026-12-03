// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/embedder"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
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

type fixtureEmbeddingTransport func(*http.Request) (*http.Response, error)

func (f fixtureEmbeddingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestQdrantArchiveIndexIsolatesTenantBYOKDimensions(t *testing.T) {
	endpoint := os.Getenv("QDRANT_TEST_URL")
	if endpoint == "" {
		t.Skip("QDRANT_TEST_URL is not configured")
	}
	var raw *sql.DB
	env := "SAKURA_DEPLOY_MODE=saas\nQDRANT_URL=" + endpoint +
		"\nQDRANT_API_KEY=" + os.Getenv("QDRANT_TEST_API_KEY") +
		"\nSAKURA_MASTER_KEK=" + strings.Repeat("17", 32) + "\n"
	server := openP1WrapupServer(t, env, nil, nil, func(db *sql.DB) {
		raw = db
		if _, err := raw.Exec(`CREATE TABLE ai_byok_credentials (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, name TEXT NOT NULL,
			provider TEXT NOT NULL, base_url TEXT NOT NULL, encrypted_api_key TEXT NOT NULL,
			key_hint TEXT NOT NULL, context_window INTEGER NOT NULL, enabled BOOLEAN NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL, UNIQUE(tenant_id, name)
		)`); err != nil {
			t.Fatal(err)
		}
	})
	t.Cleanup(server.ClosePrivateKnowledge)
	private := server.privateIndex
	if private == nil || private.backend != "qdrant" {
		t.Fatal("SaaS archive must use the isolated Qdrant backend")
	}
	platform := database.NewPlatformDB(raw)
	archive := server.deps.KnowledgeArchive
	vault := billing.NewBYOKStore(platform.Scoped(), resolveBYOKKeyRing(server.deps.Config, netpolicy.DeployModeSaaS), netpolicy.DeployModeSaaS)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	model := "fixture-byok-" + database.NewUUIDv7Hex()

	type tenantFixture struct {
		slug, host, key, source, query, vector string
		dimension                              int
		owner                                  context.Context
		chat                                   tenant.ManagedChat
		settings                               knowledgearchive.IndexSettings
		indexRequests, queryRequests           int
	}
	fixtures := []tenantFixture{
		{slug: "alpha", source: "First tenant archive fixture", vector: "[1,0]", dimension: 2},
		{slug: "beta", source: "Second tenant archive fixture", vector: "[0,1,0]", dimension: 3},
	}
	providers := make(map[string]*tenantFixture, len(fixtures))
	// Replace only network I/O. Credential resolution, the embeddings HTTP
	// request, vector validation, and the archive index are production code.
	client := &http.Client{Transport: fixtureEmbeddingTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		f := providers[r.URL.Host]
		if f == nil || r.Method != http.MethodPost || r.URL.Scheme != "https" || r.URL.Path != "/v1/embeddings" ||
			r.Header.Get("Authorization") != "Bearer "+f.key {
			t.Error("embedding request used the wrong provider or tenant credential")
			return nil, errors.New("invalid fixture embedding request")
		}
		var body struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != model || len(body.Input) != 1 {
			t.Error("embedding request did not contain the selected model and one input")
			return nil, errors.New("invalid fixture embedding body")
		}
		switch body.Input[0] {
		case f.source:
			f.indexRequests++
		case f.query:
			f.queryRequests++
		default:
			t.Error("source or search input reached the other tenant's provider")
			return nil, errors.New("unexpected fixture embedding input")
		}
		response := `{"data":[{"index":0,"embedding":` + f.vector + `}]}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}
	indexer := knowledgearchive.NewIndexer(archive, platform, private.store,
		func(c context.Context, settings knowledgearchive.IndexSettings, text string) ([]float32, error) {
			resolved, err := private.resolveEmbedding(c, settings)
			if err != nil {
				return nil, err
			}
			return embedder.RequestPrivateVector(c, resolved, client, text)
		})
	var configured []*tenantFixture
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		for _, f := range configured {
			owner := tenant.WithContext(cleanup, tenant.Context{TenantID: f.chat.TenantID, CommunityID: f.chat.CommunityID})
			if _, err := indexer.Configure(owner, f.chat, f.settings, false); err != nil {
				t.Error("retire fixture archive index:", err)
			}
		}
		for range configured {
			if worked, err := indexer.ProcessOne(cleanup); !worked || err != nil {
				t.Error("clear fixture archive vectors:", worked, err)
			}
		}
	})

	for i := range fixtures {
		f := &fixtures[i]
		f.host = f.slug + ".embedding-fixture.test"
		f.key = "credential-fixture-" + f.slug
		f.query = "find " + f.slug
		providers[f.host] = f
		account, community, err := server.tenantRepo.CreateTenant(ctx, f.slug, f.slug, "en-US", "UTC")
		if err != nil {
			t.Fatal(err)
		}
		f.owner = tenant.WithContext(ctx, tenant.Context{TenantID: account.ID, CommunityID: community.ID, ActorID: "fixture-owner"})
		chat, err := server.tenantRepo.BindManagedChat(f.owner, community.ID, -1007450321010-int64(i), tenant.ChatTypeChannel, f.slug, "")
		if err != nil {
			t.Fatal(err)
		}
		f.chat = *chat
		credential, err := vault.SaveCredential(f.owner, "fixture", "openai_compatible", "https://"+f.host+"/v1", f.key, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.settings = knowledgearchive.IndexSettings{
			CredentialID: credential.ID, Model: vectorstore.Model{ID: model, Dimension: f.dimension},
		}
		if _, err := archive.SetEnabled(f.owner, f.chat, true); err != nil {
			t.Fatal(err)
		}
		if err := archive.Apply(f.owner, f.chat, 1, []knowledgearchive.Mutation{{
			MessageID: 1, PublishedAt: time.Now().Unix() + 1, Text: f.source,
		}}); err != nil {
			t.Fatal(err)
		}
		if _, err := indexer.Configure(f.owner, f.chat, f.settings, true); err != nil {
			t.Fatal(err)
		}
		configured = append(configured, f)
	}

	for range fixtures {
		if worked, err := indexer.ProcessOne(ctx); !worked || err != nil {
			t.Fatalf("index did not accept the tenant's embedding dimension: worked=%v err=%v", worked, err)
		}
	}
	for i, f := range fixtures {
		other := fixtures[1-i]
		results, err := indexer.Search(f.owner, f.chat, f.query, 4)
		if err != nil || len(results) != 1 || results[0].MessageID != 1 || results[0].Text != f.source {
			t.Fatalf("tenant %s did not retrieve only its own archive: %v", f.slug, err)
		}
		if _, err := private.resolveEmbedding(f.owner, other.settings); !errors.Is(err, billing.ErrBYOKNotFound) {
			t.Fatalf("tenant %s was not denied the other tenant's credential: %v", f.slug, err)
		}
		if hits, err := indexer.Search(f.owner, other.chat, f.query, 4); !errors.Is(err, tenant.ErrCrossTenantAccess) || len(hits) != 0 {
			t.Fatalf("tenant %s was not denied the other tenant's archive: %v", f.slug, err)
		}
	}
	for _, f := range fixtures {
		if f.indexRequests != 1 || f.queryRequests != 1 {
			t.Fatalf("tenant %s: index and query embedding requests = %d and %d", f.slug, f.indexRequests, f.queryRequests)
		}
	}
}
