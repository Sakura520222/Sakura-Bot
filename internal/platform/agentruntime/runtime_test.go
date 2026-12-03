package agentruntime

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	_ "modernc.org/sqlite"
)

//go:embed testdata/sqlite.sql
var sqliteDDL string

type fixture struct {
	db                                      *sql.DB
	s                                       *Store
	tid, cid, asset, owner, operator, admin string
}

func (f fixture) ctx(actor string) context.Context {
	return tenant.WithContext(context.Background(), tenant.Context{TenantID: f.tid, CommunityID: f.cid, ActorID: actor})
}
func sqliteFixture(t *testing.T) fixture {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "agent.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`PRAGMA foreign_keys=ON;
	CREATE TABLE tenants(id TEXT PRIMARY KEY,status TEXT);CREATE TABLE communities(id TEXT PRIMARY KEY,tenant_id TEXT);
	CREATE TABLE user_identities(id TEXT PRIMARY KEY,user_id TEXT,provider TEXT,subject TEXT,UNIQUE(provider,subject));
	CREATE TABLE platform_users(id TEXT PRIMARY KEY,status TEXT);CREATE TABLE tenant_members(tenant_id TEXT,user_id TEXT,role TEXT,status TEXT,PRIMARY KEY(tenant_id,user_id));
	CREATE TABLE team_community_grants(tenant_id TEXT,user_id TEXT,community_id TEXT,role TEXT);
	CREATE TABLE managed_chats(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,enabled BOOLEAN,title TEXT,chat_type TEXT);
	CREATE TABLE workflow_asset_tags(tenant_id TEXT,asset_id TEXT,label TEXT,PRIMARY KEY(tenant_id,asset_id,label));
	CREATE TABLE ai_usage_records(public_id TEXT,tenant_id TEXT,idempotency_key TEXT,total_cost_micros INTEGER,input_tokens INTEGER,output_tokens INTEGER);` + sqliteDDL)
	if err != nil {
		t.Fatal(err)
	}
	return seedSQLiteAgentTenant(t, db, New(database.NewPlatformDB(db), database.DialectSQLite, nil))
}

func seedSQLiteAgentTenant(t *testing.T, db *sql.DB, s *Store) fixture {
	t.Helper()
	f := fixture{db: db, s: s, tid: database.NewUUIDv7Hex(), cid: database.NewUUIDv7Hex(), asset: database.NewUUIDv7Hex(), owner: database.NewUUIDv7Hex(), operator: database.NewUUIDv7Hex(), admin: database.NewUUIDv7Hex()}
	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	must(`INSERT INTO tenants(id,status) VALUES(?,'active')`, f.tid)
	must(`INSERT INTO communities(id,tenant_id) VALUES(?,?)`, f.cid, f.tid)
	must(`INSERT INTO managed_chats(id,tenant_id,community_id,enabled,title,chat_type) VALUES(?,?,?,TRUE,'untrusted title','channel')`, f.asset, f.tid, f.cid)
	for actor, role := range map[string]string{f.owner: "tenant_owner", f.operator: "community_member", f.admin: "community_member"} {
		must(`INSERT INTO platform_users(id,status) VALUES(?,'active')`, actor)
		must(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')`, f.tid, actor, role)
	}
	for actor, role := range map[string]string{f.admin: "community_admin", f.operator: "operator"} {
		must(`INSERT INTO team_community_grants(tenant_id,user_id,community_id,role) VALUES(?,?,?,?)`, f.tid, actor, f.cid, role)
	}
	return f
}
func (f fixture) configure(t *testing.T, max int) int {
	t.Helper()
	p := Policy{Enabled: true, Model: "fixture", MaxSteps: max, Timeout: 300}
	if err := f.s.Configure(f.ctx(f.owner), f.cid, p); err != nil {
		t.Fatal(err)
	}
	if err := f.s.GrantTags(f.ctx(f.admin), f.cid, 1, []string{"reviewed"}); err != nil {
		t.Fatal(err)
	}
	return 2
}
func (f fixture) start(t *testing.T, key string, version int) string {
	t.Helper()
	id, err := f.s.Start(f.ctx(f.operator), f.cid, key, StartRequest{Asset: f.asset, Instruction: "Prepare a draft for review", Version: version, PriceVersion: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}
func propose(name, args string) PlanResult {
	return PlanResult{Calls: []llm.ToolCall{{ID: "fixture", Type: "function", Function: llm.FunctionCall{Name: name, Arguments: args}}}}
}
func (f fixture) work(t *testing.T) {
	t.Helper()
	ok, err := f.s.ProcessOne(t.Context())
	if err != nil || !ok {
		t.Fatalf("work: %t %v", ok, err)
	}
}
func (f fixture) detail(t *testing.T, id string) Detail {
	t.Helper()
	d, err := f.s.Detail(f.ctx(f.owner), f.cid, id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}
func exerciseAgent(t *testing.T, f fixture) {
	t.Helper()
	v := f.configure(t, 8)
	var target string
	calls := 0
	f.s.plan = func(ctx context.Context, in PlanInput) (PlanResult, error) {
		calls++
		if err := in.Authorize(ctx); err != nil {
			return PlanResult{}, err
		}
		var defs []any
		if json.Unmarshal(in.Tools, &defs) != nil || len(defs) != 5 || !strings.Contains(*in.Messages[0].Content, "untrusted") {
			t.Fatal("registry or trust boundary missing")
		}
		switch in.Run.Step {
		case 1:
			return propose("inspect_asset", `{}`), nil
		case 2:
			return propose("create_draft", `{"title":"Post","body":"Draft body"}`), nil
		case 3:
			return propose("add_tag", `{"label":"Reviewed"}`), nil
		case 4:
			for _, m := range in.Messages {
				if m.Role == "tool" && m.Content != nil {
					var result struct {
						Data struct {
							ID string `json:"draft_id"`
						} `json:"untrusted_tool_result"`
					}
					_ = json.Unmarshal([]byte(*m.Content), &result)
					if result.Data.ID != "" {
						target = result.Data.ID
					}
				}
			}
			if target == "" {
				t.Fatal("no scoped draft ID in tool history")
			}
			return propose("delete_draft", fmt.Sprintf(`{"draft_id":%q}`, target)), nil
		default:
			return PlanResult{Text: "Completed"}, nil
		}
	}
	id := f.start(t, "single", v)
	if again := f.start(t, "single", v); again != id {
		t.Fatal("duplicate run")
	}
	for range 7 {
		f.work(t)
	}
	d := f.detail(t, id)
	if d.Run.State != "approval" || d.Run.Step != 4 || d.Steps[3].Risk != 3 || d.Steps[3].Output != "Post" {
		t.Fatalf("pending approval %+v", d)
	}
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM agent_drafts WHERE tenant_id=? AND id=?`, f.tid, target).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err := f.s.Decide(f.ctx(f.operator), f.cid, id, 4, true); !errors.Is(err, ErrDenied) {
		t.Fatal(err)
	}
	if err := f.s.Decide(f.ctx(f.admin), f.cid, id, 4, true); !errors.Is(err, ErrDenied) {
		t.Fatal(err)
	}
	if err := f.s.Decide(f.ctx(f.owner), f.cid, id, 3, true); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	ref := TelegramRef(d.Run, d.Steps[3])
	if ref == "" || len("ag_y_"+ref) > 64 {
		t.Fatal("invalid callback reference")
	}
	for actor, subject := range map[string]string{f.owner: "101", f.operator: "102"} {
		if _, err := f.db.Exec(`INSERT INTO user_identities(id,user_id,provider,subject) VALUES(?,?,'telegram_oidc',?)`, database.NewUUIDv7Hex(), actor, subject); err != nil {
			t.Fatal(err)
		}
	}
	yes := true
	if _, err := f.s.TelegramDecision(t.Context(), 102, ref, "", &yes); !errors.Is(err, ErrDenied) {
		t.Fatal("operator approval", err)
	}
	if _, err := f.s.TelegramDecision(t.Context(), 103, ref, "", &yes); !errors.Is(err, ErrDenied) {
		t.Fatal("unlinked actor", err)
	}
	approval, err := f.s.TelegramDecision(t.Context(), 101, ref, "", nil)
	if err != nil || approval.Target != "Post" || approval.Actor != f.owner {
		t.Fatal(approval, err)
	}
	if _, err = f.s.TelegramDecision(t.Context(), 101, ref, f.operator, &yes); !errors.Is(err, ErrDenied) {
		t.Fatal("relinked actor", err)
	}
	if _, err = f.s.TelegramDecision(t.Context(), 101, ref, approval.Actor, &yes); err != nil {
		t.Fatal(err)
	}
	restarted := New(f.s.db, f.s.dialect, f.s.plan)
	f.s = restarted
	f.work(t)
	f.work(t)
	d = f.detail(t, id)
	if d.Run.State != "done" || d.Run.Result != "Completed" || calls != 5 || d.Steps[3].DecidedBy != f.owner {
		t.Fatalf("completion: %+v calls %d", d, calls)
	}
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM agent_drafts WHERE tenant_id=? AND id=?`, f.tid, target).Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM workflow_asset_tags WHERE tenant_id=? AND asset_id=? AND label='reviewed'`, f.tid, f.asset).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err := f.s.Decide(f.ctx(f.owner), f.cid, id, 4, true); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}
func TestAgentRiskWorkflowAndRestart(t *testing.T) { exerciseAgent(t, sqliteFixture(t)) }

func TestAgentTenantIsolation(t *testing.T) {
	local := sqliteFixture(t)
	foreign := seedSQLiteAgentTenant(t, local.db, local.s)
	exerciseAgentTenantIsolation(t, local, foreign)
}

func exerciseAgentTenantIsolation(t *testing.T, local, foreign fixture) {
	t.Helper()
	localVersion := local.configure(t, 5)
	foreignVersion := foreign.configure(t, 5)
	foreign.s.plan = func(_ context.Context, in PlanInput) (PlanResult, error) {
		if in.Run.Step == 1 {
			return propose("create_draft", `{"title":"Foreign draft","body":"Foreign draft body"}`), nil
		}
		return PlanResult{Text: "Draft created"}, nil
	}
	foreignRun := foreign.start(t, "create-foreign-draft", foreignVersion)
	for range 3 {
		foreign.work(t)
	}
	if detail := foreign.detail(t, foreignRun); detail.Run.State != "done" {
		t.Fatalf("foreign draft setup did not finish: %+v", detail.Run)
	}
	foreignOverview, err := foreign.s.Overview(foreign.ctx(foreign.owner), foreign.cid)
	if err != nil || len(foreignOverview.Drafts) != 1 {
		t.Fatalf("expected one existing foreign draft, got %d: %v", len(foreignOverview.Drafts), err)
	}
	foreignDraft := foreignOverview.Drafts[0]

	plannerCalls := 0
	local.s.plan = func(_ context.Context, in PlanInput) (PlanResult, error) {
		plannerCalls++
		if in.Run.AssetID != local.asset || in.Run.CommunityID != local.cid || in.Run.TenantID != local.tid {
			t.Fatalf("planner received a run outside the local asset: %+v", in.Run)
		}
		return propose("delete_draft", fmt.Sprintf(`{"draft_id":%q}`, foreignDraft.ID)), nil
	}
	localCtx := local.ctx(local.operator)
	id, err := local.s.Start(localCtx, local.cid, "use-foreign-asset", StartRequest{
		Asset: foreign.asset, Instruction: "Review asset", Version: localVersion, PriceVersion: "v1",
	})
	if id != "" || !errors.Is(err, ErrMissing) {
		t.Fatalf("foreign asset returned id=%q err=%v, want ErrMissing", id, err)
	}
	localOverview, err := local.s.Overview(localCtx, local.cid)
	if err != nil || len(localOverview.Runs) != 0 {
		t.Fatalf("foreign asset start left %d local runs: %v", len(localOverview.Runs), err)
	}
	if worked, err := local.s.ProcessOne(t.Context()); err != nil || worked || plannerCalls != 0 {
		t.Fatalf("foreign asset made work available: worked=%t plannerCalls=%d err=%v", worked, plannerCalls, err)
	}

	id = local.start(t, "use-foreign-draft", localVersion)
	local.work(t)
	detail := local.detail(t, id)
	if plannerCalls != 1 || detail.Run.State != "blocked" || detail.Run.Reason != "tool_not_authorized" || detail.Run.Result != "" || len(detail.Steps) != 1 {
		t.Fatalf("foreign draft plan was not blocked: calls=%d detail=%+v", plannerCalls, detail)
	}
	if step := detail.Steps[0]; step.Tool != "delete_draft" || step.State != "blocked" || step.Output != "" || step.Decision != "" {
		t.Fatalf("blocked draft step returned output or entered approval: %+v", step)
	}
	if err = local.s.Decide(local.ctx(local.owner), local.cid, id, 1, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("blocked draft step was approvable: %v", err)
	}
	foreignOverview, err = foreign.s.Overview(foreign.ctx(foreign.owner), foreign.cid)
	if err != nil || len(foreignOverview.Drafts) != 1 || foreignOverview.Drafts[0] != foreignDraft {
		t.Fatalf("foreign draft did not remain intact: %+v, %v", foreignOverview.Drafts, err)
	}
}

func TestAgentPlannerCapacityIsSharedAcrossTenants(t *testing.T) {
	busy := sqliteFixture(t)
	quiet := seedSQLiteAgentTenant(t, busy.db, busy.s)
	busyVersion, quietVersion := busy.configure(t, 4), quiet.configure(t, 4)
	ready := busy.start(t, "ready-tool", busyVersion)
	busy.s.plan = func(context.Context, PlanInput) (PlanResult, error) {
		return propose("inspect_asset", `{}`), nil
	}
	busy.work(t)
	if d := busy.detail(t, ready); d.Run.State != "ready" {
		t.Fatalf("expected ready tool before contention: %+v", d.Run)
	}
	first := busy.start(t, "blocking-plan", busyVersion)
	second := busy.start(t, "second-plan", busyVersion)
	expired := busy.start(t, "expired-plan", busyVersion)
	for i, id := range []string{first, second, expired, ready} {
		due := time.Now().Add(time.Duration(i-5) * time.Second).UnixMilli()
		if _, err := busy.db.Exec(`UPDATE agent_runs SET available_at=? WHERE tenant_id=? AND id=?`, due, busy.tid, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := busy.db.Exec(`UPDATE agent_runs SET state='planning',lease_id='expired' WHERE tenant_id=? AND id=?`, busy.tid, expired); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	busy.s.plan = func(ctx context.Context, in PlanInput) (PlanResult, error) {
		if in.Run.ID == first {
			close(entered)
			<-ctx.Done()
			return PlanResult{}, ctx.Err()
		}
		return PlanResult{Text: "completed"}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	joined := make(chan error, 1)
	go func() {
		_, err := busy.s.ProcessOne(ctx)
		joined <- err
	}()
	defer func() {
		cancel()
		if joined != nil {
			select {
			case <-joined:
			case <-time.After(time.Second):
				t.Error("planner failed to stop")
			}
		}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first planner never started")
	}

	busy.work(t)
	if d := busy.detail(t, expired); d.Run.State != "interrupted" {
		t.Fatalf("saturated tenant's expired lease was not recovered: %+v", d.Run)
	}
	busy.work(t)
	if d := busy.detail(t, ready); d.Run.State != "queued" || len(d.Steps) != 1 || d.Steps[0].State != "executed" {
		t.Fatalf("saturated tenant's ready tool was not executed: %+v", d)
	}
	if worked, err := busy.s.ProcessOne(ctx); worked || err != nil {
		t.Fatalf("only blocked planners remain, should wait: worked=%t err=%v", worked, err)
	}
	other := quiet.start(t, "quiet-plan", quietVersion)
	quiet.work(t)
	if d := quiet.detail(t, other); d.Run.State != "done" {
		t.Fatalf("another tenant's plan was blocked: %+v", d.Run)
	}
	if d := busy.detail(t, second); d.Run.State != "queued" {
		t.Fatalf("second plan took the other tenant's capacity: %+v", d.Run)
	}
	if err := busy.s.Cancel(busy.ctx(busy.operator), busy.cid, first); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-joined:
		joined = nil
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("cancelled planner did not release the slot")
	}
	busy.work(t)
	if d := busy.detail(t, second); d.Run.State != "done" {
		t.Fatalf("released capacity did not resume the second plan: %+v", d.Run)
	}
}

func TestAgentGuardrails(t *testing.T) {
	for _, c := range []struct{ name, args, reason string }{
		{"add_tag", `{"label":"not-granted"}`, "tool_not_authorized"}, {"change_policy", `{}`, "unknown_tool"},
		{"create_draft", `{"title":"p","body":"b","tenant_id":"other"}`, "invalid_arguments"},
		{"delete_draft", `{"draft_id":"12345678901234567890123456789012"}`, "tool_not_authorized"},
		{"inspect_asset", `{}`, "repeated_step"},
	} {
		t.Run(c.reason+c.name, func(t *testing.T) {
			f := sqliteFixture(t)
			v := f.configure(t, 5)
			f.s.plan = func(context.Context, PlanInput) (PlanResult, error) { return propose(c.name, c.args), nil }
			id := f.start(t, "key", v)
			f.work(t)
			if c.reason == "repeated_step" {
				f.work(t)
				f.work(t)
			}
			d := f.detail(t, id)
			if d.Run.State != "blocked" || d.Run.Reason != c.reason {
				t.Fatal(d.Run)
			}
			if _, err := f.s.Detail(tenant.WithContext(t.Context(), tenant.Context{TenantID: database.NewUUIDv7Hex(), ActorID: f.owner}), f.cid, id); err == nil {
				t.Fatal("cross-tenant read")
			}
		})
	}
}
func TestAgentLimitsAndMutablePermissions(t *testing.T) {
	t.Run("turns", func(t *testing.T) {
		f := sqliteFixture(t)
		v := f.configure(t, 1)
		f.s.plan = func(context.Context, PlanInput) (PlanResult, error) { return propose("inspect_asset", "{}"), nil }
		id := f.start(t, "k", v)
		for range 3 {
			f.work(t)
		}
		if d := f.detail(t, id); d.Run.Reason != "step_limit" {
			t.Fatal(d.Run)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		f := sqliteFixture(t)
		v := f.configure(t, 4)
		id := f.start(t, "k", v)
		f.s.now = func() time.Time { return time.Now().Add(time.Hour) }
		f.work(t)
		if d := f.detail(t, id); d.Run.State != "timed_out" {
			t.Fatal(d.Run)
		}
	})
	t.Run("grant author revoked", func(t *testing.T) {
		f := sqliteFixture(t)
		v := f.configure(t, 2)
		f.s.plan = func(context.Context, PlanInput) (PlanResult, error) {
			return propose("add_tag", `{"label":"reviewed"}`), nil
		}
		id := f.start(t, "k", v)
		f.work(t)
		if _, err := f.db.Exec(`UPDATE tenant_members SET status='removed' WHERE tenant_id=? AND user_id=?`, f.tid, f.admin); err != nil {
			t.Fatal(err)
		}
		f.work(t)
		if d := f.detail(t, id); d.Run.State != "blocked" {
			t.Fatal(d.Run)
		}
	})
	t.Run("asset moved", func(t *testing.T) {
		f := sqliteFixture(t)
		v := f.configure(t, 2)
		id := f.start(t, "k", v)
		if _, err := f.db.Exec(`UPDATE managed_chats SET community_id='elsewhere' WHERE tenant_id=? AND id=?`, f.tid, f.asset); err != nil {
			t.Fatal(err)
		}
		f.work(t)
		if d := f.detail(t, id); d.Run.State != "blocked" {
			t.Fatal(d.Run)
		}
	})
	t.Run("SQL rollback before step acknowledgment", func(t *testing.T) {
		f := sqliteFixture(t)
		v := f.configure(t, 3)
		f.s.plan = func(context.Context, PlanInput) (PlanResult, error) {
			return propose("create_draft", `{"title":"x","body":"y"}`), nil
		}
		id := f.start(t, "k", v)
		f.work(t)
		if _, err := f.db.Exec(`CREATE TRIGGER fail_tool_log BEFORE UPDATE ON agent_steps WHEN NEW.state='executed' BEGIN SELECT RAISE(FAIL,'fixture'); END`); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.ProcessOne(t.Context()); err == nil {
			t.Fatal("expected fault")
		}
		o, err := f.s.Overview(f.ctx(f.owner), f.cid)
		if err != nil || len(o.Drafts) != 0 {
			t.Fatal(o.Drafts, err)
		}
		if _, err = f.db.Exec("DROP TRIGGER fail_tool_log"); err != nil {
			t.Fatal(err)
		}
		f.work(t)
		d := f.detail(t, id)
		if d.Steps[0].State != "executed" {
			t.Fatal(d)
		}
		o, err = f.s.Overview(f.ctx(f.owner), f.cid)
		if err != nil || len(o.Drafts) != 1 {
			t.Fatal(o.Drafts, err)
		}
	})
}
func TestAgentCancelAndAmbiguousPlanning(t *testing.T) {
	for _, cancelRun := range []bool{true, false} {
		t.Run(fmt.Sprint(cancelRun), func(t *testing.T) {
			f := sqliteFixture(t)
			v := f.configure(t, 4)
			started := make(chan struct{})
			var count atomic.Int32
			f.s.plan = func(ctx context.Context, in PlanInput) (PlanResult, error) {
				count.Add(1)
				close(started)
				<-ctx.Done()
				return PlanResult{}, ctx.Err()
			}
			id := f.start(t, "k", v)
			service, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := f.s.ProcessOne(service); done <- err }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("not started")
			}
			if cancelRun {
				if err := f.s.Cancel(f.ctx(f.operator), f.cid, id); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("cancellation did not reach planner")
			}
			if !cancelRun {
				f.s = New(f.s.db, f.s.dialect, f.s.plan)
				f.s.now = func() time.Time { return time.Now().Add(planLease + time.Second) }
				f.work(t)
			}
			d := f.detail(t, id)
			want := "cancelled"
			if !cancelRun {
				want = "interrupted"
			}
			if d.Run.State != want || count.Load() != 1 {
				t.Fatal(d.Run, count.Load())
			}
		})
	}
}

func TestAgentApprovalRequiresCurrentGrantAtExecution(t *testing.T) {
	f := sqliteFixture(t)
	v := f.configure(t, 3)
	target := database.NewUUIDv7Hex()
	if _, err := f.db.Exec(`INSERT INTO agent_drafts(id,tenant_id,community_id,asset_id,run_id,step_no,title,body,created_at) VALUES(?,?,?,?,?,1,'kept','body',0)`, target, f.tid, f.cid, f.asset, database.NewUUIDv7Hex()); err != nil {
		t.Fatal(err)
	}
	f.s.plan = func(context.Context, PlanInput) (PlanResult, error) {
		return propose("delete_draft", fmt.Sprintf(`{"draft_id":%q}`, target)), nil
	}
	id := f.start(t, "reject", v)
	f.work(t)
	if err := f.s.Decide(f.ctx(f.owner), f.cid, id, 1, false); err != nil {
		t.Fatal(err)
	}
	if f.detail(t, id).Run.State != "rejected" {
		t.Fatal("manual rejection lost")
	}
	id = f.start(t, "approve", v)
	f.work(t)
	if err := f.s.Decide(f.ctx(f.owner), f.cid, id, 1, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE tenant_members SET status='removed' WHERE tenant_id=? AND user_id=?`, f.tid, f.owner); err != nil {
		t.Fatal(err)
	}
	f.work(t)
	d, err := f.s.Detail(f.ctx(f.operator), f.cid, id)
	if err != nil || d.Run.Reason != "approver_revoked" {
		t.Fatal(d, err)
	}
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM agent_drafts WHERE tenant_id=? AND id=?`, f.tid, target).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}
