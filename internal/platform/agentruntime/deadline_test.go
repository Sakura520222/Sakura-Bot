package agentruntime

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

// deadlineAfterChecks simulates time passing between the operation's checks
// without delaying SQLite or the worker goroutine.
func deadlineAfterChecks(s *Store, deadline int64, timely int) {
	at := time.UnixMilli(deadline)
	s.now = func() time.Time {
		if timely > 0 {
			timely--
			return at.Add(-time.Millisecond)
		}
		return at
	}
}

func TestAgentApprovalCannotBeWrittenOrAppliedAfterDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		decide bool
		checks int
	}{
		{"decision after authorization", true, 1},
		{"decision update crosses deadline", true, 2},
		{"tool admission", false, 3},
		{"tool write crosses deadline", false, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exerciseAgentApprovalDeadline(t, sqliteFixture(t), tc.decide, tc.checks)
		})
	}
}

func exerciseAgentApprovalDeadline(t *testing.T, f fixture, duringDecision bool, checks int) {
	t.Helper()
	now := time.Now()
	previousClock := f.s.now
	defer func() { f.s.now = previousClock }()
	f.s.now = func() time.Time { return now }
	version := f.configure(t, 3)
	id := f.start(t, "deadline", version)
	deadline := f.detail(t, id).Run.Deadline
	target := database.NewUUIDv7Hex()
	if _, err := f.db.Exec(`INSERT INTO agent_drafts(id,tenant_id,community_id,asset_id,run_id,step_no,title,body,created_at)
		VALUES(?,?,?,?,?,1,'kept','body',0)`, target, f.tid, f.cid, f.asset, database.NewUUIDv7Hex()); err != nil {
		t.Fatal(err)
	}
	tool := lookupTool("delete_draft")
	args := fmt.Sprintf(`{"draft_id":%q}`, target)
	if _, err := f.db.Exec(`INSERT INTO agent_steps(tenant_id,run_id,step_no,state,tool_name,risk,arguments,signature,inference_key,created_at,updated_at)
		VALUES(?,?,1,'approval','delete_draft',3,?,?,?,0,0)`, f.tid, id, args, signature(tool, []byte(args)), keyFor(id, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE agent_runs SET state='approval',step_no=1,available_at=? WHERE tenant_id=? AND id=?`, deadline, f.tid, id); err != nil {
		t.Fatal(err)
	}
	approve := func() error { return f.s.Decide(f.ctx(f.owner), f.cid, id, 1, true) }
	if duringDecision {
		deadlineAfterChecks(f.s, deadline, checks)
		if err := approve(); !errors.Is(err, ErrConflict) {
			t.Fatalf("expired approval was accepted: %v", err)
		}
		detail := f.detail(t, id)
		if detail.Run.State != "approval" || len(detail.Steps) != 1 || detail.Steps[0].Decision != "" {
			t.Fatalf("expired approval changed the stored decision: %+v", detail)
		}
	} else {
		if err := approve(); err != nil {
			t.Fatal(err)
		}
		deadlineAfterChecks(f.s, deadline, checks)
	}
	f.work(t)
	detail := f.detail(t, id)
	if detail.Run.State != "timed_out" || detail.Run.Reason != "deadline" || len(detail.Steps) != 1 || detail.Steps[0].State != "timed_out" {
		t.Fatalf("expired step was not stopped: %+v", detail)
	}
	var remaining int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM agent_drafts WHERE tenant_id=? AND id=?`, f.tid, target).Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("expired execution changed the draft: remaining=%d err=%v", remaining, err)
	}
}

func TestAgentPlannerDeadlineBeforeDispatchAndCommit(t *testing.T) {
	f := sqliteFixture(t)
	start := time.Now()
	f.s.now = func() time.Time { return start }
	v := f.configure(t, 3)
	id := f.start(t, "expiring-dispatch", v)
	r := f.detail(t, id).Run
	f.s.plan = func(context.Context, PlanInput) (PlanResult, error) {
		t.Fatal("planner was called after its deadline")
		return PlanResult{}, nil
	}
	deadlineAfterChecks(f.s, r.Deadline, 4)
	f.work(t)
	if detail := f.detail(t, id); detail.Run.State != "timed_out" || detail.Run.Result != "" {
		t.Fatalf("expired model call did not time out: %+v", detail.Run)
	}

	f.s.now = func() time.Time { return start }
	id = f.start(t, "expiring-reply", v)
	r = f.detail(t, id).Run
	r.lease = database.NewUUIDv7Hex()
	if _, err := f.db.Exec(`UPDATE agent_runs SET state='planning',step_no=1,lease_id=? WHERE tenant_id=? AND id=?`, r.lease, f.tid, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO agent_steps(tenant_id,run_id,step_no,state,inference_key,created_at,updated_at)
		VALUES(?,?,1,'planning',?,0,0)`, f.tid, id, keyFor(id, 1)); err != nil {
		t.Fatal(err)
	}
	ctx := f.ctx(f.operator)
	deadlineAfterChecks(f.s, r.Deadline, 1)
	if err := f.s.checkPlan(ctx, r); !errors.Is(err, ErrConflict) {
		t.Fatalf("model admission was allowed after authorizing locks crossed deadline: %v", err)
	}
	deadlineAfterChecks(f.s, r.Deadline, 1)
	if err := f.s.completePlan(ctx, PlanInput{Run: r}, PlanResult{Text: "expired reply"}, nil); err != nil {
		t.Fatal(err)
	}
	if detail := f.detail(t, id); detail.Run.State != "timed_out" || detail.Run.Result != "" || detail.Steps[0].State != "timed_out" {
		t.Fatalf("expired model reply was committed: %+v", detail)
	}
}
