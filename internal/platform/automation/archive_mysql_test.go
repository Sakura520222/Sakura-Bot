package automation

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLWorkflowArchiveAndRestore(t *testing.T) {
	raw, name := openWorkflowMySQL(t)
	ctx := t.Context()
	migrate := func(version int) {
		t.Helper()
		runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()[:version]...)
		if err != nil {
			t.Fatal(err)
		}
		runner.LockName = name
		if _, err := runner.Apply(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}
	migrate(58)
	db := database.NewPlatformDB(raw)
	principal, err := identity.NewService(db, database.DialectMySQL).SetupLocalAdmin(ctx, "archive_fixture", "Archive fixture", "ExamplePassword123")
	if err != nil {
		t.Fatal(err)
	}
	tid, cid := tenant.DefaultTenantID, tenant.DefaultCommunityID
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid, ActorID: principal.UserID})
	repo := tenantstore.NewRepository(db)
	a, err := repo.BindManagedChat(ctx, cid, -1001010000001, tenant.ChatTypeChannel, "Archive A", "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := repo.BindManagedChat(ctx, cid, -1001010000002, tenant.ChatTypeChannel, "Archive B", "")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID > b.ID {
		a, b = b, a
	}
	now := time.Date(2026, 2, 12, 12, 0, 0, 0, time.UTC)
	finished := time.Date(2026, 2, 1, 0, 5, 0, 0, time.FixedZone("UTC+8", 8*60*60)).UnixMilli()
	cutoff := now.Add(-workflowArchiveAge)
	s := New(db, database.DialectMySQL, nil)
	s.now = func() time.Time { return now }
	def := Definition{Name: "Archive fixture", Trigger: Manual, Then: []Step{{Kind: "notice", Text: "archive test"}}}
	rule, err := s.Save(ctx, cid, "", 0, true, def)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := raw.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(want int, query string, args ...any) {
		t.Helper()
		var got int
		if err := raw.QueryRowContext(ctx, query, args...).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: count %d, want %d, err %v", query, got, want, err)
		}
	}
	exec(`INSERT INTO event_partition_locks(tenant_id,community_id,asset_id,head_seq,tail_seq,due_at)
		VALUES(?,?,?,2,3,0),(?,?,?,3,2,0)`, tid, cid, a.ID, tid, cid, b.ID)
	seed := func(asset, key, state string, seq, updated int64) string {
		id := database.NewUUIDv7Hex()
		exec(`INSERT INTO event_outbox(public_id,tenant_id,community_id,asset_id,workflow_id,version,seq,kind,source_key,message_id,revision)
		   VALUES(?,?,?,?,?,?,?,?,?,5,7)`, id, tid, cid, asset, rule.ID, rule.Version, seq, Manual, principal.UserID+"."+key)
		exec(`INSERT INTO workflow_runs(id,tenant_id,community_id,workflow_id,version,state,step,created_at,updated_at)
		   VALUES(?,?,?,?,?,?,1,?,?)`, id, tid, cid, rule.ID, rule.Version, state, updated-1000, updated)
		return id
	}
	cancelled := seed(a.ID, "legacy-cancelled", "cancelled", 1, finished)
	failed := seed(a.ID, "legacy-failed", "failed", 2, finished)
	future := seed(a.ID, "legacy-future", "cancelled", 3, finished)
	done := seed(b.ID, "legacy-done", "done", 1, finished)
	recent := seed(b.ID, "legacy-recent", "done", 2, cutoff.Add(time.Hour).UnixMilli())
	for _, id := range []string{cancelled, done} {
		exec(`INSERT INTO workflow_actions(run_id,step,tenant_id,kind,detail,created_at)
			VALUES(?,0,?,'notice','stored action',?)`, id, tid, finished)
	}
	for _, id := range []string{cancelled, failed} {
		exec(`INSERT INTO event_dead_letters(run_id,tenant_id,reason,created_at)
			VALUES(?,?,'execution_failed',?)`, id, tid, finished)
	}
	var oldNumber int64
	if err := raw.QueryRowContext(ctx, "SELECT id FROM event_outbox WHERE public_id=?", done).Scan(&oldNumber); err != nil {
		t.Fatal(err)
	}
	migrate(59)
	migrate(59)
	migrate(58)
	original, err := s.ReadForMember(ctx, cid)
	if err != nil || len(original.Runs) != 5 || len(original.Activity) != 2 {
		t.Fatalf("V58 history changed during migration: %+v %v", original, err)
	}
	if n, err := s.ArchiveBatch(ctx, cutoff); err != nil || n != 0 {
		t.Fatalf("archive armed during upgrade: %d %v", n, err)
	}
	if err := s.SetArchiveEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	guard, err := raw.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Rollback()
	var head int64
	if err := guard.QueryRowContext(ctx, `SELECT head_seq FROM event_partition_locks WHERE tenant_id=? AND community_id=? AND asset_id=? FOR UPDATE`, tid, cid, a.ID).Scan(&head); err != nil {
		t.Fatal(err)
	}
	batch, cancel := context.WithTimeout(ctx, 4*time.Second)
	n, err := s.ArchiveBatch(batch, cutoff)
	cancel()
	if err != nil || n != 1 || head != 2 {
		t.Fatalf("archive waited on the worker's partition or missed the idle one: %d %v", n, err)
	}
	count(1, "SELECT COUNT(*) FROM workflow_event_archive WHERE id=? AND archive_month='202601'", done)
	count(1, "SELECT COUNT(*) FROM event_outbox WHERE public_id=?", cancelled)
	if err := guard.Rollback(); err != nil {
		t.Fatal(err)
	}
	exec(`CREATE TRIGGER fixture_archive_delete_error BEFORE DELETE ON event_outbox
		FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic archive failure'`)
	if n, err := s.ArchiveBatch(ctx, cutoff); err == nil || n != 0 {
		t.Fatalf("partial archive was not rolled back: %d %v", n, err)
	}
	count(0, "SELECT COUNT(*) FROM workflow_event_archive WHERE id=?", cancelled)
	count(1, "SELECT COUNT(*) FROM workflow_actions WHERE run_id=?", cancelled)
	count(1, "SELECT COUNT(*) FROM event_outbox WHERE public_id=?", cancelled)
	exec("DROP TRIGGER fixture_archive_delete_error")
	if n, err := s.ArchiveBatch(ctx, cutoff); err != nil || n != 1 {
		t.Fatalf("eligible cancelled run not archived: %d %v", n, err)
	}
	if n, err := s.ArchiveBatch(ctx, cutoff); err != nil || n != 0 {
		t.Fatalf("hot records were selected for archive: %d %v", n, err)
	}
	count(3, "SELECT COUNT(*) FROM event_outbox WHERE public_id IN (?,?,?)", failed, future, recent)
	count(0, "SELECT COUNT(*) FROM workflow_actions WHERE run_id IN (?,?)", cancelled, done)
	count(2, "SELECT COUNT(*) FROM workflow_action_archive WHERE run_id IN (?,?)", cancelled, done)
	count(1, "SELECT COUNT(*) FROM workflow_event_archive WHERE id=? AND dead_letter_reason='execution_failed'", cancelled)
	current, err := s.ReadForMember(ctx, cid)
	if err != nil || !reflect.DeepEqual(current, original) {
		t.Fatalf("archive changed visible history: %+v %v", current, err)
	}
	if replay, err := s.Start(ctx, cid, rule.ID, b.ID, "legacy-done"); err != nil || replay != done {
		t.Fatalf("archived deduplication returned %q: %v", replay, err)
	}
	count(1, "SELECT COUNT(*) FROM event_partition_locks WHERE asset_id=? AND head_seq=3 AND tail_seq=2", b.ID)
	if err := s.Decide(ctx, cid, done, "cancel", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("archived history accepted an action: %v", err)
	}
	if _, err := s.RestoreArchiveBatch(ctx); !errors.Is(err, ErrArchiveEnabled) {
		t.Fatalf("concurrent archival was not blocked on restore: %v", err)
	}
	if err := s.SetArchiveEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []int{1, 1, 0} {
		if n, err := s.RestoreArchiveBatch(ctx); err != nil || n != expected {
			t.Fatalf("restore batch returned %d, want %d: %v", n, expected, err)
		}
	}
	if status, err := s.ArchiveStatus(ctx); err != nil || status.Runs != 0 || status.Enabled {
		t.Fatalf("incomplete restore: %+v %v", status, err)
	}
	count(1, "SELECT COUNT(*) FROM event_outbox WHERE public_id=? AND id=? AND seq=1 AND revision=7", done, oldNumber)
	count(1, "SELECT COUNT(*) FROM event_dead_letters WHERE run_id=? AND reason='execution_failed' AND created_at=?", cancelled, finished)
	count(2, "SELECT COUNT(*) FROM workflow_actions WHERE run_id IN (?,?) AND detail='stored action'", cancelled, done)
	if worked, err := s.ProcessOne(ctx); err != nil || worked {
		t.Fatalf("restored sequences re-entered dispatch: %v %v", worked, err)
	}
	if err := s.SetArchiveEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if n, err := s.ArchiveBatch(ctx, cutoff); err != nil || n != 1 {
			t.Fatalf("restored history did not archive again: %d %v", n, err)
		}
	}
	exec("DELETE FROM managed_chats WHERE tenant_id=? AND id=?", tid, b.ID)
	count(0, "SELECT COUNT(*) FROM workflow_event_archive WHERE id=?", done)
	count(0, "SELECT COUNT(*) FROM workflow_action_archive WHERE run_id=?", done)
	count(1, "SELECT COUNT(*) FROM workflow_event_archive WHERE id=?", cancelled)
}
