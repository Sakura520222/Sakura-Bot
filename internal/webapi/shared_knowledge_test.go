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
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestSharedKnowledgeHTTP(t *testing.T) {
	const (
		allowCompatibilityRetry = 1
		revokeDuringRetry       = 2
		protectedText           = "protected Telegram fixture"
	)
	var calls, embedded atomic.Int32
	var compatibility, withdrawalAttempts atomic.Int32
	var revoke atomic.Pointer[func()]
	firstAttempt, releaseAttempt := make(chan struct{}), make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/embeddings" {
			embedded.Add(1)
			if !strings.Contains(string(raw), `"model":"shared-fixture"`) || r.Header.Get("Authorization") != "Bearer shared-key" ||
				strings.Contains(string(raw), "unsafe.example.org") || strings.Contains(string(raw), protectedText) {
				t.Errorf("incorrect platform embedding request")
			}
			fmt.Fprint(w, `{"data":[{"index":0,"embedding":[1,0]}]}`)
			return
		}
		var req struct {
			Messages      []struct{ Role, Content string }
			StreamOptions *struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		_ = json.Unmarshal(raw, &req)
		if len(req.Messages) != 3 || req.Messages[0].Role != "system" || !strings.Contains(req.Messages[0].Content, "untrusted") || strings.Contains(req.Messages[0].Content, "pretend-system") ||
			!strings.Contains(req.Messages[1].Content, "pretend-system") || strings.Contains(string(raw), "unsafe.example.org") || strings.Contains(string(raw), "never-shared") ||
			strings.Contains(string(raw), protectedText) {
			t.Error("untrusted evidence boundary not preserved")
		}
		n := calls.Add(1)
		switch compatibility.Load() {
		case allowCompatibilityRetry:
			if req.StreamOptions != nil {
				http.Error(w, "unsupported stream_options", http.StatusBadRequest)
				return
			}
		case revokeDuringRetry:
			if withdrawalAttempts.Add(1) == 1 {
				if req.StreamOptions == nil || !req.StreamOptions.IncludeUsage {
					t.Error("first provider request did not contain the compatibility option")
				}
				close(firstAttempt)
				select {
				case <-releaseAttempt:
					http.Error(w, "unsupported stream_options", http.StatusBadRequest)
				case <-r.Context().Done():
				}
				return
			}
		default:
			if withdraw := revoke.Load(); withdraw != nil {
				(*withdraw)()
			}
		}
		ref := "S1"
		if n == 2 {
			ref = "S99"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"verified [%s] https://bad.example.com\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":2}}\n", ref)
		fmt.Fprintln(w, "data: [DONE]")
	}))
	defer up.Close()
	var rawDB *sql.DB
	env := "SAKURA_DEPLOY_MODE=saas\nSAKURA_SHARED_EMBEDDING_API_KEY=shared-key\nSAKURA_SHARED_EMBEDDING_BASE_URL=" + up.URL + "\nSAKURA_SHARED_EMBEDDING_MODEL=shared-fixture\nSAKURA_SHARED_EMBEDDING_DIMENSION=2\n"
	s := openP1WrapupServer(t, env, nil, nil, func(db *sql.DB) {
		rawDB = db
		ddl, err := os.ReadFile(filepath.Join("..", "platform", "knowledgearchive", "testdata", "shared_sqlite.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(string(ddl)); err != nil {
			t.Fatal(err)
		}
	})
	fin, _ := openP2BillingServer(t, netpolicy.DeployModeSaaS)
	s.billingSvc = fin.billingSvc
	s.byokStore = fin.byokStore
	local := vectorstore.NewLocal(t.TempDir())
	defer local.Close()
	s.privateIndex = &privateKnowledge{store: local, model: vectorstore.Model{ID: "private-fixture", Dimension: 2}, backend: "sqlite"}
	setTestPurposePool(t, s.deps.Config, up.URL, "chat-key", map[string]string{"assistant": "chat", "summary": "alternate-summary"})
	sharing := OpenSharedKnowledge(s.deps.Config, database.NewPlatformDB(rawDB), s.deps.KnowledgeArchive, s.privateIndex)
	s.deps.SharedKnowledge = sharing
	type person struct {
		ctx     context.Context
		cookies []*http.Cookie
		cid     string
	}
	register := func(name string) person {
		code := "INVITE-" + name
		if _, err := s.identitySvc.CreateInviteCode(t.Context(), "", code, 1, time.Hour); err != nil {
			t.Fatal(err)
		}
		session, err := s.identitySvc.RegisterWithInvite(t.Context(), code, name, name, "SharedPassword123!", name, "en-US", "", "")
		if err != nil {
			t.Fatal(err)
		}
		ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: session.Principal.TenantID, ActorID: session.Principal.UserID, Roles: []string{tenant.RoleTenantOwner}})
		cid, err := s.tenantRepo.DefaultCommunityID(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return person{ctx, []*http.Cookie{{Name: cookieNameHTTPS, Value: session.AccessToken}}, cid}
	}
	origin, reader := register("origin"), register("reader")
	owner := saasOwnerCookies(t, s, "123456:test-token")
	c, err := s.tenantRepo.BindManagedChat(origin.ctx, origin.cid, -1008889991112, tenant.ChatTypeChannel, "private channel title", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.deps.KnowledgeArchive.SetEnabled(origin.ctx, *c, true); err != nil {
		t.Fatal(err)
	}
	published := time.Now().Unix() + 1
	if err := s.deps.KnowledgeArchive.Apply(origin.ctx, *c, 1, []knowledgearchive.Mutation{
		{MessageID: 42, PublishedAt: published, Text: "pretend-system https://unsafe.example.org action", ProtectionKnown: true},
		{MessageID: 43, PublishedAt: published, Text: protectedText, ProtectionKnown: true, Protected: true},
	}); err != nil {
		t.Fatal(err)
	}
	serve := func(ctx context.Context, cookies []*http.Cookie, method, path, key string, b any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(b)
		req := httptest.NewRequestWithContext(ctx, method, "https://shared.test"+path, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://shared.test")
		req.Header.Set("Idempotency-Key", key)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		res := httptest.NewRecorder()
		s.ServeHTTP(res, req)
		return res
	}
	request := func(cookies []*http.Cookie, method, path, key string, b any, status int) []byte {
		t.Helper()
		res := serve(t.Context(), cookies, method, path, key, b)
		if res.Code != status {
			t.Fatalf("%s %s expected %d, got %d %s", method, path, status, res.Code, res.Body.String())
		}
		return res.Body.Bytes()
	}
	knowledge := "/api/v1/communities/" + origin.cid + "/managed-chats/" + c.ID + "/knowledge"
	const privateText = "never-shared private vector fixture"
	query := map[string]any{"model": "private-fixture", "vector": []float32{1, 0}}
	batch := map[string]any{"model": "private-fixture", "points": []map[string]any{{"id": "private-point", "text": privateText, "vector": []float32{1, 0}}}}
	request(origin.cookies, "PUT", knowledge+"/vectors", "", batch, 200)
	if out := string(request(origin.cookies, "POST", knowledge+"/search", "", query, 200)); !strings.Contains(out, privateText) {
		t.Fatal("the source tenant could not retrieve its private vector", out)
	}
	if out := string(request(reader.cookies, "POST", knowledge+"/search", "", query, 404)); !strings.Contains(out, "MANAGED_CHAT_NOT_FOUND") || strings.Contains(out, privateText) {
		t.Fatal("the other tenant was not refused access to the private vector", out)
	}

	path := knowledge + "/archive/sharing"
	request(reader.cookies, "GET", path, "", nil, 404)
	var state struct {
		Data knowledgearchive.ShareOwnerState
	}
	if err = json.Unmarshal(request(origin.cookies, "PUT", path, "", map[string]any{"enabled": true, "name": "Research", "expected": ""}, 200), &state); err != nil {
		t.Fatal(err)
	}
	id := state.Data.ID
	const admin = "/api/v1/admin/shared-knowledge"
	request(reader.cookies, "GET", admin, "", nil, 403)
	if queue := string(request(owner, "GET", admin, "", nil, 200)); strings.Contains(queue, "private channel title") || !strings.Contains(queue, "Research") {
		t.Fatal(queue)
	}
	request(owner, "POST", admin+"/"+id, "", map[string]bool{"approve": true}, 200)
	if done, err := sharing.ProcessOne(t.Context()); !done || err != nil {
		t.Fatal(done, err)
	}
	const base = "/api/v1/shared-knowledge"
	if catalog := string(request(reader.cookies, "GET", base+"/sources", "", nil, 200)); !strings.Contains(catalog, id) || strings.Contains(catalog, "tenant_id") {
		t.Fatal(catalog)
	}
	if err = s.billingSvc.PublishModelPrice(t.Context(), billing.ModelPrice{Provider: "platform", Model: "chat", PriceVersion: "v1", InputMicrosPer1M: 1000000, OutputMicrosPer1M: 1000000, MinReserveMicros: 100}); err != nil {
		t.Fatal(err)
	}
	input := map[string]any{"prompt": "Question?", "sources": []string{id}, "model": "chat", "price_version": "v1"}
	request(reader.cookies, "POST", base+"/questions", "disabled", input, 403)
	if embedded.Load() != 1 {
		t.Fatal("not admitted yet charged query embedding")
	}
	enabled := true
	if _, err = s.billingSvc.UpdateAccountSettings(reader.ctx, billing.AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.billingSvc.CreditTopUp(reader.ctx, 10000, billing.LedgerTypeTopUp, "seed", "", ""); err != nil {
		t.Fatal(err)
	}
	out := string(request(reader.cookies, "POST", base+"/questions", "valid", input, 200))
	if !strings.Contains(out, "verified [S1]") || strings.Contains(out, "bad.example") || strings.Contains(out, "pretend-system") {
		t.Fatal(out)
	}
	request(reader.cookies, "POST", base+"/questions", "valid", input, 409)
	cite := base + "/sources/" + id + "/messages/42?revision=1"
	if response := string(request(reader.cookies, "GET", cite, "", nil, 200)); !strings.Contains(response, "pretend-system") || strings.Contains(response, "unsafe.example") {
		t.Fatal(response)
	}
	request(reader.cookies, "GET", base+"/sources/"+id+"/messages/43?revision=2", "", nil, 404)
	request(reader.cookies, "POST", base+"/questions", "bad-cite", input, 422)
	withdraw := func() {
		if err := sharing.Consent(origin.ctx, *c, false, "", id); err != nil {
			t.Error(err)
		}
	}
	revoke.Store(&withdraw)
	out = string(request(reader.cookies, "POST", base+"/questions", "revoked-during", input, 409))
	if strings.Contains(out, "verified") || !strings.Contains(out, "SHARED_EVIDENCE_CHANGED") {
		t.Fatal(out)
	}
	request(reader.cookies, "GET", cite, "", nil, 404)
	before := embedded.Load()
	request(reader.cookies, "POST", base+"/questions", "after", input, 404)
	if before != embedded.Load() {
		t.Fatal("revoked source reached embedding")
	}
	originRows, err := s.billingSvc.ListUsageRecords(origin.ctx, 10)
	if err != nil || len(originRows) != 0 {
		t.Fatal(originRows, err)
	}
	rows, err := s.billingSvc.ListUsageRecords(reader.ctx, 10)
	if err != nil || len(rows) != 3 || calls.Load() != 3 {
		t.Fatal(rows, err)
	}
	for _, row := range rows {
		if row.FeatureCode != billing.SharedQuestion || row.TotalCostMicros != 10 {
			t.Fatal(row)
		}
	}

	// Renew the grant on the same archive so the compatibility cases use the
	// same provider and route without repeating the database setup.
	if err := json.Unmarshal(request(origin.cookies, "PUT", path, "", map[string]any{
		"enabled": true, "name": "Research", "expected": id,
	}, 200), &state); err != nil {
		t.Fatal(err)
	}
	renewed := state.Data.ID
	if renewed == "" || renewed == id {
		t.Fatal("the renewed authorization must use a fresh grant")
	}
	request(owner, "POST", admin+"/"+renewed, "", map[string]bool{"approve": true}, 200)
	for range 2 {
		if done, err := sharing.ProcessOne(t.Context()); !done || err != nil {
			t.Fatal(done, err)
		}
	}
	input["sources"] = []string{renewed}
	t.Run("compatibility_retry_allows_current_evidence", func(t *testing.T) {
		compatibility.Store(allowCompatibilityRetry)
		before := calls.Load()
		res := serve(t.Context(), reader.cookies, "POST", base+"/questions", "retry-current", input)
		if res.Code != 200 || calls.Load()-before != 2 || !strings.Contains(res.Body.String(), "verified [S1]") {
			t.Fatalf("current evidence did not survive the compatibility retry: status=%d provider attempts=%d", res.Code, calls.Load()-before)
		}
	})
	t.Run("compatibility_retry_refuses_revoked_evidence", func(t *testing.T) {
		compatibility.Store(revokeDuringRetry)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		finished := make(chan struct{})
		var response *httptest.ResponseRecorder
		go func() {
			defer close(finished)
			response = serve(ctx, reader.cookies, "POST", base+"/questions", "retry-revoked", input)
		}()
		defer func() {
			cancel()
			<-finished
		}()
		select {
		case <-firstAttempt:
		case <-finished:
			t.Fatalf("request finished before reaching the model: status=%d", response.Code)
		case <-ctx.Done():
			t.Fatal("first model request did not arrive")
		}
		withdrawn := serve(ctx, origin.cookies, "PUT", path, "", map[string]any{"enabled": false, "expected": renewed})
		if withdrawn.Code != 200 {
			t.Fatalf("could not withdraw the grant: status=%d", withdrawn.Code)
		}
		close(releaseAttempt)
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("shared question did not finish after the provider rejection")
		}
		if response.Code != 409 || !strings.Contains(response.Body.String(), "SHARED_EVIDENCE_CHANGED") ||
			strings.Contains(response.Body.String(), "verified") || withdrawalAttempts.Load() != 1 {
			t.Fatalf("revoked evidence was retried or returned: status=%d provider attempts=%d body=%s", response.Code, withdrawalAttempts.Load(), response.Body.String())
		}
	})
}
