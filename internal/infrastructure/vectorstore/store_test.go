// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package vectorstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestLocalPrivateIndex(t *testing.T) {
	dir := t.TempDir()
	first, second := NewLocal(dir), NewLocal(dir)
	t.Cleanup(func() { _ = first.Close(); _ = second.Close() })
	runPrivateIndexContract(t, first, second)
}

func TestQdrantPrivateIndex(t *testing.T) {
	endpoint := os.Getenv("QDRANT_TEST_URL")
	if endpoint == "" {
		t.Skip("QDRANT_TEST_URL is not configured")
	}
	apiKey := os.Getenv("QDRANT_TEST_API_KEY")
	first, err := NewQdrant(endpoint, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewQdrant(endpoint, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	runPrivateIndexContract(t, first, second)
}

func scopedChat(t *testing.T, tid, community, chat string, model Model) (context.Context, Scope) {
	t.Helper()
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tid})
	scope, err := NewScope(ctx, &tenant.ManagedChat{TenantID: tid, CommunityID: community, ID: chat}, model)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, scope
}

func runPrivateIndexContract(t *testing.T, first, second Store) {
	t.Helper()
	var unique [8]byte
	_, _ = rand.Read(unique[:])
	model := Model{ID: "test-private-" + hex.EncodeToString(unique[:]), Dimension: 2}
	a, scopeA := scopedChat(t, "tenant-a", "community", "chat", model)
	b, scopeB := scopedChat(t, "tenant-b", "community", "chat", model)
	_, otherChat := scopedChat(t, "tenant-a", "community", "other-chat", model)
	_, otherCommunity := scopedChat(t, "tenant-a", "other-community", "chat", model)
	_, otherModel := scopedChat(t, "tenant-a", "community", "chat", Model{ID: model.ID + "-another-model", Dimension: 2})
	_, otherDim := scopedChat(t, "tenant-a", "community", "chat", Model{ID: model.ID, Dimension: 3})
	query := []float32{1, 0}
	point := func(text string, vector []float32) []Point {
		return []Point{{ID: "same/external-id", Text: text, Vector: vector}}
	}
	check := func(store Store, ctx context.Context, scope Scope, vec []float32, want string) {
		t.Helper()
		got, err := store.Search(ctx, scope, vec, 5)
		if err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if len(got) != 0 {
				t.Fatal("private data visible in an empty scope")
			}
		} else if len(got) != 1 || got[0].ID != "same/external-id" || got[0].Text != want {
			t.Fatal("unexpected document in scoped results")
		}
	}
	check(first, a, scopeA, query, "")
	// Start the two clients together to cover collection initialization and
	// writes with overlapping external IDs across tenants.
	ready := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-ready
		results <- first.Upsert(a, scopeA, point("private A", []float32{0, 1}))
	}()
	go func() {
		<-ready
		results <- second.Upsert(b, scopeB, point("private B", query))
	}()
	close(ready)
	errA, errB := <-results, <-results
	if errA != nil || errB != nil {
		t.Fatalf("concurrent tenant writes: %v, %v", errA, errB)
	}
	check(second, a, scopeA, query, "private A")
	archive, err := NewArchiveScope(a, &tenant.ManagedChat{TenantID: "tenant-a", CommunityID: "community", ID: "chat"}, model, "generation")
	if err != nil {
		t.Fatal(err)
	}
	if err = first.Upsert(a, archive, point("private archive revision", query)); err != nil {
		t.Fatal(err)
	}
	check(second, a, archive, query, "private archive revision")
	if err = second.ClearArchive(a, archive); err != nil {
		t.Fatal(err)
	}
	check(first, a, archive, query, "")
	check(second, a, scopeA, query, "private A")
	check(first, b, scopeB, query, "private B")
	check(first, a, otherChat, query, "")
	check(first, a, otherCommunity, query, "")
	check(first, a, otherModel, query, "")
	check(first, a, otherDim, []float32{1, 0, 0}, "")
	if err := second.Upsert(a, otherDim, point("different dimension", []float32{0, 1, 0})); err != nil {
		t.Fatal(err)
	}
	check(first, a, scopeA, query, "private A")
	check(first, a, otherDim, []float32{1, 0, 0}, "different dimension")

	if _, err := first.Search(t.Context(), scopeA, query, 5); !errors.Is(err, tenant.ErrMissingTenantContext) {
		t.Fatalf("caller without a tenant accessed a scope: %v", err)
	}
	if err := first.Delete(b, scopeA, []string{"same/external-id"}); !errors.Is(err, tenant.ErrCrossTenantAccess) {
		t.Fatalf("cross-tenant scope reused: %v", err)
	}
	invalid := []Point{{ID: "incomplete", Text: "valid", Vector: query}, {ID: "wrong-dimension", Text: "invalid", Vector: []float32{1}}}
	if err := first.Upsert(a, scopeA, invalid); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid batch accepted: %v", err)
	}
	check(first, a, scopeA, query, "private A")
	if err := second.Upsert(a, scopeA, point("updated A", query)); err != nil {
		t.Fatal(err)
	}
	check(first, a, scopeA, query, "updated A")
	for range 2 {
		if err := second.Delete(a, scopeA, []string{"same/external-id"}); err != nil {
			t.Fatal(err)
		}
	}
	check(first, a, scopeA, query, "")
	check(first, b, scopeB, query, "private B")
}

func TestLocalEvictsInactivePartitionsAndKeepsTheirData(t *testing.T) {
	store := NewLocal(t.TempDir())
	t.Cleanup(func() { _ = store.Close() })
	model := Model{ID: "embedding", Dimension: 2}
	ctx, first := scopedChat(t, "tenant", "community", "first", model)
	point := []Point{{ID: "id", Text: "data", Vector: []float32{1, 0}}}
	if err := store.Upsert(ctx, first, point); err != nil {
		t.Fatal(err)
	}
	for i := range localPartitions {
		_, scope := scopedChat(t, "tenant", "community", string(rune('a'+i)), model)
		if err := store.Upsert(ctx, scope, point); err != nil {
			t.Fatal(err)
		}
	}
	if store.lru.Len() != localPartitions || store.byKey[first.partitionKey()] != nil {
		t.Fatal("least-recently-used partition was not evicted")
	}
	hits, err := store.Search(ctx, first, point[0].Vector, 1)
	if err != nil || len(hits) != 1 || hits[0].Text != "data" {
		t.Fatalf("reopened partition lost its data: %v", err)
	}
}
