package qaruntime

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/handlers"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/sessions"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestMySQLSubmissionDraftConfirmationAtomic(t *testing.T) {
	raw := isolatedQABillingDB(t)
	manager := &db.Manager{DB: raw}
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenant.DefaultTenantID, CommunityID: tenant.DefaultCommunityID})
	if err := manager.InitMainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	state := sessions.NewStore(manager.ScopedDB(), database.DialectMySQL)
	const actor = 192
	const key = "qa:81"
	ref, err := state.Put(ctx, sessions.KindSubmissionFSM, actor, key, "synthetic sealed draft", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	store := &submissionStore{db: manager}
	confirmation := &handlers.SubmissionRecord{SubmitterID: actor, Title: strings.Repeat("x", 501), Draft: &handlers.SubmissionDraftRef{ID: ref.ID, Key: key}}
	if _, err := store.CreateSubmission(ctx, confirmation); err == nil {
		t.Fatal("invalid submission was created")
	}
	if _, err := state.Get(ctx, sessions.KindSubmissionFSM, actor, key); err != nil {
		t.Fatalf("failed insert erased draft: %v", err)
	}
	confirmation.Title = "restored title"

	results := make([]error, 2)
	var wait sync.WaitGroup
	for i := range results {
		wait.Go(func() { _, results[i] = store.CreateSubmission(ctx, confirmation) })
	}
	wait.Wait()
	committed, consumed := 0, 0
	for _, err := range results {
		switch {
		case err == nil:
			committed++
		case errors.Is(err, handlers.ErrSubmissionDraftExpired):
			consumed++
		default:
			t.Fatalf("unexpected confirmation result: %v", err)
		}
	}
	if committed != 1 || consumed != 1 {
		t.Fatalf("draft accepted more than once: %v", results)
	}
	var count int
	if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM submissions WHERE tenant_id=? AND community_id=? AND submitter_id=?`,
		tenant.DefaultTenantID, tenant.DefaultCommunityID, actor).Scan(&count); err != nil || count != 1 {
		t.Fatalf("scope or count mismatch: %d %v", count, err)
	}
	if _, err := state.Get(ctx, sessions.KindSubmissionFSM, actor, key); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("confirmed draft remains: %v", err)
	}
}
