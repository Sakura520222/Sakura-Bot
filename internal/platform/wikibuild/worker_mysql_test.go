package wikibuild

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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
	"github.com/go-sql-driver/mysql"
)

func buildDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN is not configured")
	}
	c, e := mysql.ParseDSN(dsn)
	if e != nil {
		t.Fatal(e)
	}
	c.DBName = ""
	c.ParseTime = true
	c.Loc = time.UTC
	admin, e := sql.Open("mysql", c.FormatDSN())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { admin.Close() })
	name := "sakura_wbuild_" + database.NewUUIDv7Hex()
	if _, e = admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if _, e := admin.Exec("DROP DATABASE " + name); e != nil {
			t.Error(e)
		}
	})
	c.DBName = name
	db, e := sql.Open("mysql", c.FormatDSN())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	runner, e := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if e != nil {
		t.Fatal(e)
	}
	runner.LockName = name
	if _, e = runner.Apply(t.Context(), db); e != nil {
		t.Fatal(e)
	}
	return db
}

func TestMySQLWikiBuildRecovery(t *testing.T) {
	db := buildDB(t)
	pdb := database.NewPlatformDB(db)
	bill := billing.NewService(pdb, database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	spaces := wikispaces.New(pdb, database.DialectMySQL, bill)
	archive := knowledgearchive.NewStore(pdb.Scoped(), database.DialectMySQL)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := db.Exec(q, args...); e != nil {
			t.Fatal(e)
		}
	}
	count := func(want int, q string, args ...any) {
		t.Helper()
		var n int
		if e := db.QueryRow(q, args...).Scan(&n); e != nil || n != want {
			t.Fatalf("count %d want %d: %v", n, want, e)
		}
	}
	const original = "The synthetic release is on Friday."
	const otherSecret = "OUTSIDE_THIS_TENANT"
	type fixture struct {
		context      context.Context
		tc           tenant.Context
		space, asset string
	}
	seed := func(slug string, chatID int64, body string) fixture {
		t.Helper()
		ten, c, e := repo.CreateTenant(t.Context(), slug, slug, "en-US", "UTC")
		if e != nil {
			t.Fatal(e)
		}
		uid := database.NewUUIDv7Hex()
		exec("INSERT INTO platform_users(id,username,display_name) VALUES(?,?,?)", uid, "test"+slug, slug)
		exec("INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')", ten.ID, uid)
		tc := tenant.Context{TenantID: ten.ID, CommunityID: c.ID, ActorID: uid, Roles: []string{tenant.RoleTenantOwner}}
		ctx := tenant.WithContext(t.Context(), tc)
		asset, e := repo.BindManagedChat(ctx, c.ID, chatID, tenant.ChatTypeChannel, slug, "")
		if e != nil {
			t.Fatal(e)
		}
		if _, e = archive.SetEnabled(ctx, *asset, true); e != nil {
			t.Fatal(e)
		}
		if e = archive.Apply(ctx, *asset, 1, []knowledgearchive.Mutation{{MessageID: 10, PublishedAt: time.Now().Unix() + 2, ProtectionKnown: true, Text: body},
			{MessageID: 11, PublishedAt: time.Now().Unix() + 2, ProtectionKnown: true, Protected: true, Text: "PROTECTED_FIXTURE"}}); e != nil {
			t.Fatal(e)
		}
		space, e := spaces.Create(ctx, c.ID, slug, slug)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = spaces.SetGrant(ctx, c.ID, space.ID, asset.ID, 0, true); e != nil {
			t.Fatal(e)
		}
		return fixture{ctx, tc, space.ID, asset.ID}
	}
	a := seed("first", -1000000000005, original)
	b := seed("second", -1000000000006, otherSecret)
	var gen, review atomic.Int32
	entered, resume := make(chan struct{}, 1), make(chan struct{})
	defer func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
	}()
	var mode atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer fixture-only" || !strings.Contains(string(raw), original) || strings.Contains(string(raw), otherSecret) || strings.Contains(string(raw), "PROTECTED_FIXTURE") {
			t.Errorf("unexpected provider scope")
			w.WriteHeader(400)
			return
		}
		var req struct{ Model string }
		if e := json.Unmarshal(raw, &req); e != nil {
			t.Error(e)
			return
		}
		var body string
		switch req.Model {
		case "generator":
			if !strings.Contains(string(raw), "synthetic-key-collision-check") {
				gen.Add(1)
			}
			if mode.Load() == 4 {
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-resume:
				case <-r.Context().Done():
					return
				case <-time.After(15 * time.Second):
					return
				}
			}
			body = `{"paragraphs":[{"text":"The release is scheduled for Friday.","source":1,"quote":"synthetic release is on Friday"}]}`
			if mode.Load() == 2 {
				body = `{"paragraphs":[{"text":"Wrong","source":1,"quote":"not in the evidence"}]}`
			}
			if mode.Load() == 3 {
				w.WriteHeader(503)
				return
			}
		case "reviewer":
			review.Add(1)
			body = `{"approved":true,"reason":"Supported","claims":[{"index":1,"status":"supported","reason":"Friday matches the source"}]}`
			if mode.Load() == 1 {
				body = `{"approved":false,"reason":"Unsupported","claims":[{"index":1,"status":"unsupported","reason":"synthetic rejection"}]}`
			}
		default:
			t.Error("unknown model")
			w.WriteHeader(400)
			return
		}
		evt, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": body}, "finish_reason": "stop"}}, "usage": map[string]int{"prompt_tokens": 12, "completion_tokens": 4}})
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", evt)
	}))
	defer up.Close()
	models := func(stage string) llm.AIConfig {
		m := "generator"
		if stage == "review" {
			m = "reviewer"
		}
		return llm.AIConfig{BaseURL: up.URL, APIKey: "fixture-only", Model: m}
	}
	flows := automation.New(pdb, database.DialectMySQL, nil)
	rule, e := flows.Save(a.context, a.tc.CommunityID, "", 0, true, automation.Definition{Name: "Classified claims", Asset: a.asset, Trigger: automation.AIClassified, Contains: "wiki supported", Then: []automation.Step{{Kind: "notice", Text: "Supported claim"}}, Otherwise: []automation.Step{{Kind: "notice", Text: "Needs review"}}})
	if e != nil {
		t.Fatal(e)
	}
	newWorker := func() *Service { v := New(pdb, spaces, bill, nil, models); v.UseWorkflowSignals(flows); return v }
	s := newWorker()
	for _, m := range []string{"generator", "reviewer"} {
		if e := bill.PublishModelPrice(a.context, billing.ModelPrice{Provider: "platform", Model: m, PriceVersion: "v1", InputMicrosPer1M: 1000000, OutputMicrosPer1M: 2000000, MinReserveMicros: 5, ContextWindow: 64000}); e != nil {
			t.Fatal(e)
		}
	}
	if _, _, e := bill.CreditTopUp(a.context, 5000, billing.LedgerTypeTopUp, "wiki-test-seed", "", ""); e != nil {
		t.Fatal(e)
	}
	ai := true
	if _, e := bill.UpdateAccountSettings(a.context, billing.AccountSettingsPatch{AIEnabled: &ai}); e != nil {
		t.Fatal(e)
	}
	in := Input{Slug: "release", Title: "Synthetic release", AssetID: a.asset, Limit: 10, Generate: Route{Model: "generator", PriceVersion: "v1"}, Review: Route{Model: "reviewer", PriceVersion: "v1"}}
	add := func(key string) Job {
		t.Helper()
		j, e := s.Enqueue(a.context, a.tc.CommunityID, a.space, key, in)
		if e != nil {
			t.Fatal(e)
		}
		return j
	}
	step := func() {
		t.Helper()
		worked, e := s.RunOne(t.Context())
		if e != nil || !worked {
			t.Fatalf("worker %v: %v", worked, e)
		}
	}
	check := func(j Job, state string) {
		t.Helper()
		count(1, "SELECT COUNT(*) FROM wiki_space_builds WHERE tenant_id=? AND id=? AND state=?", a.tc.TenantID, j.ID, state)
	}
	if _, e := s.Enqueue(b.context, a.tc.CommunityID, a.space, "foreign", in); !errors.Is(e, ErrForbidden) {
		t.Fatalf("foreign enqueue %v", e)
	}
	if _, e := s.List(b.context, a.tc.CommunityID, a.space); !errors.Is(e, ErrForbidden) {
		t.Fatalf("foreign list %v", e)
	}
	bad := in
	bad.Review = bad.Generate
	if _, e := s.Enqueue(a.context, a.tc.CommunityID, a.space, "same", bad); !errors.Is(e, ErrInvalid) {
		t.Fatalf("same reviewer %v", e)
	}
	j := add("same-request")
	// A direct completion caller may supply any idempotency key in its own
	// namespace. It cannot preempt a Wiki stage or furnish its result.
	_, collisionErr := bill.Complete(a.context, nil, models("generate"), billing.CompletionRequest{Prompt: "synthetic-key-collision-check " + original, Model: "generator", PriceVersion: "v1"}, billing.WikiCallKey(j.ID, "generate"))
	if collisionErr != nil {
		t.Fatal(collisionErr)
	}
	if j.ID != add("same-request").ID {
		t.Fatal("request not idempotent")
	}
	bad = in
	bad.Title = "Other title"
	if _, e := s.Enqueue(a.context, a.tc.CommunityID, a.space, "same-request", bad); !errors.Is(e, ErrConflict) {
		t.Fatal("changed input reused")
	}
	// The provider and its usage are durable, but the worker dies before its next phase.
	exec("CREATE TRIGGER fixture_stop_transition BEFORE UPDATE ON wiki_space_builds FOR EACH ROW BEGIN IF NEW.state='reviewing' AND OLD.state='generating' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic interrupted transition'; END IF; END")
	step()
	check(j, "generating")
	count(1, "SELECT COUNT(*) FROM wiki_space_build_outputs WHERE tenant_id=? AND job_id=?", a.tc.TenantID, j.ID)
	exec("DROP TRIGGER fixture_stop_transition")
	exec("UPDATE wiki_space_builds SET due_at=0 WHERE tenant_id=? AND id=?", a.tc.TenantID, j.ID)
	s = newWorker()
	step()
	check(j, "reviewing")
	step()
	check(j, "saving")
	exec("CREATE TRIGGER fixture_stop_save BEFORE UPDATE ON wiki_space_builds FOR EACH ROW BEGIN IF NEW.state='ready' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic lost draft acknowledgment'; END IF; END")
	step()
	check(j, "saving")
	exec("DROP TRIGGER fixture_stop_save")
	exec("UPDATE wiki_space_builds SET due_at=0 WHERE tenant_id=? AND id=?", a.tc.TenantID, j.ID)
	step()
	check(j, "ready")
	count(1, "SELECT COUNT(*) FROM wiki_space_revisions WHERE tenant_id=? AND space_id=? AND markdown LIKE '%[1]%' AND state='draft'", a.tc.TenantID, a.space)
	count(1, "SELECT COUNT(*) FROM wiki_space_evidence WHERE tenant_id=? AND message_id=10 AND excerpt='synthetic release is on Friday'", a.tc.TenantID)
	count(2, "SELECT COUNT(*) FROM ai_usage_records WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND feature_code IN ('wiki_generate','wiki_review') AND input_tokens=12 AND output_tokens=4 AND total_cost_micros=20", a.tc.TenantID, a.tc.CommunityID, a.asset)
	count(0, "SELECT COUNT(*) FROM ai_usage_records WHERE tenant_id=?", b.tc.TenantID)
	count(0, "SELECT COUNT(*) FROM wiki_space_build_outputs WHERE tenant_id=?", a.tc.TenantID)
	if gen.Load() != 1 || review.Load() != 1 {
		t.Fatal("duplicate paid dispatch")
	}
	runFlow := func() {
		t.Helper()
		v, e := flows.ProcessOne(t.Context())
		if !v || e != nil {
			t.Fatal("classification workflow", v, e)
		}
	}
	runFlow()
	count(1, "SELECT COUNT(*) FROM workflow_actions WHERE tenant_id=? AND detail='Supported claim'", a.tc.TenantID)
	count(0, "SELECT COUNT(*) FROM workflow_signals WHERE tenant_id=?", b.tc.TenantID)
	// A slow call can outlive its worker's lease. A second replica must observe
	// the sending journal and later recover the first replica's single receipt.
	mode.Store(4)
	racing := add("two-workers")
	finished := make(chan error, 1)
	go func() { _, e := s.RunOne(t.Context()); finished <- e }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("provider dispatch missing")
	}
	worked, e := newWorker().RunOne(t.Context())
	if e != nil || worked {
		t.Fatalf("second worker claimed live lease: %v %v", worked, e)
	}
	exec("UPDATE wiki_space_builds SET lease_until=0 WHERE tenant_id=? AND id=?", a.tc.TenantID, racing.ID)
	worked, e = newWorker().RunOne(t.Context())
	if e != nil || !worked {
		t.Fatalf("expired job was not reclaimed: %v %v", worked, e)
	}
	close(resume)
	select {
	case e := <-finished:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out recovering response")
	}
	exec("UPDATE wiki_space_builds SET due_at=0 WHERE tenant_id=? AND id=?", a.tc.TenantID, racing.ID)
	step()
	step()
	step()
	check(racing, "ready")
	mode.Store(1)
	rejected := add("reject")
	step()
	step()
	check(rejected, "rejected")
	runFlow()
	runFlow()
	count(1, "SELECT COUNT(*) FROM workflow_actions WHERE tenant_id=? AND detail='Needs review'", a.tc.TenantID)
	count(1, "SELECT COUNT(*) FROM wiki_space_builds WHERE tenant_id=? AND id=? AND JSON_UNQUOTE(JSON_EXTRACT(review_summary,'$.claims[0].status'))='unsupported' AND JSON_UNQUOTE(JSON_EXTRACT(review_summary,'$.model'))='reviewer'", a.tc.TenantID, rejected.ID)
	jobs, e := s.List(a.context, a.tc.CommunityID, a.space)
	if e != nil || len(jobs) == 0 {
		t.Fatal("review report unavailable", e)
	}
	for _, result := range jobs {
		if result.ID == rejected.ID && (!strings.Contains(string(result.ReviewSummary), "unsupported") || strings.Contains(string(result.ReviewSummary), "synthetic rejection")) {
			t.Fatal("review report missing or unsanitized")
		}
	}
	mode.Store(2)
	invalid := add("invented")
	step()
	check(invalid, "failed")
	mode.Store(3)
	unknown := add("uncertain")
	step()
	check(unknown, "uncertain")
	mode.Store(0)
	// Delay an otherwise eligible workflow until after source withdrawal.
	queued := add("queued-event")
	step()
	step()
	step()
	check(queued, "ready")
	revoked := add("revoked-grant")
	step()
	if _, e := spaces.SetGrant(a.context, a.tc.CommunityID, a.space, a.asset, 1, false); e != nil {
		t.Fatal(e)
	}
	if _, e := spaces.SetGrant(a.context, a.tc.CommunityID, a.space, a.asset, 2, true); e != nil {
		t.Fatal(e)
	}
	step()
	check(revoked, "failed")
	runFlow()
	count(1, "SELECT COUNT(*) FROM workflow_runs WHERE tenant_id=? AND workflow_id=? AND state='cancelled'", a.tc.TenantID, rule.ID)
	removed := add("demoted")
	exec("UPDATE tenant_members SET role='community_member' WHERE tenant_id=? AND user_id=?", a.tc.TenantID, a.tc.ActorID)
	step()
	check(removed, "failed")
	count(3, "SELECT COUNT(*) FROM wiki_space_revisions WHERE tenant_id=?", a.tc.TenantID)
	if gen.Load() != 7 || review.Load() != 4 {
		t.Fatalf("model calls %d/%d", gen.Load(), review.Load())
	}
}
