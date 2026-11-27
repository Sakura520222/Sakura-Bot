package vectorstore

import (
	"context"
	"net/http"
	"os"
	"testing"
)

// Run against an isolated Qdrant cluster with three replicas per shard. The
// harness stops the permanent write leader between seed and outage, then
// restores it before recovery. Each phase uses the same fixture model.
func TestQdrantClusterPrivateIndex(t *testing.T) {
	phase := os.Getenv("QDRANT_CLUSTER_TEST_PHASE")
	if phase == "" {
		t.Skip("QDRANT_CLUSTER_TEST_PHASE is not configured")
	}
	endpointA := os.Getenv("QDRANT_CLUSTER_TEST_ENDPOINT_A")
	endpointB := os.Getenv("QDRANT_CLUSTER_TEST_ENDPOINT_B")
	fixture := os.Getenv("QDRANT_CLUSTER_TEST_FIXTURE")
	if endpointA == endpointB || !validKey(fixture) {
		t.Fatal("configure two distinct Qdrant peers and a fixture identifier")
	}
	apiKey := os.Getenv("QDRANT_CLUSTER_TEST_API_KEY")
	first, err := NewQdrant(endpointA, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewQdrant(endpointB, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	model := Model{ID: "test-cluster-" + fixture, Dimension: 2}
	t.Logf("collection=%s", collectionPath(model))
	a, scopeA := scopedChat(t, "tenant-a", "community", "chat", model)
	b, scopeB := scopedChat(t, "tenant-b", "community", "chat", model)
	_, otherChat := scopedChat(t, "tenant-a", "community", "other-chat", model)
	query := []float32{1, 0}
	const id = "same/external-id"
	point := func(text string) []Point {
		return []Point{{ID: id, Text: text, Vector: query}}
	}
	check := func(store Store, ctx context.Context, scope Scope, want string) {
		t.Helper()
		got, err := store.Search(ctx, scope, query, 5)
		if err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if len(got) != 0 {
				t.Fatalf("expected an empty scope, got %d points", len(got))
			}
			return
		}
		if len(got) != 1 || got[0].ID != id || got[0].Text != want {
			t.Fatalf("expected only %q in the scope, got %+v", want, got)
		}
	}
	checkSeed := func() {
		t.Helper()
		for _, store := range []Store{first, second} {
			check(store, a, scopeA, "private A")
			check(store, b, scopeB, "private B")
			check(store, a, otherChat, "")
		}
	}
	switch phase {
	case "seed":
		if err := first.Upsert(a, scopeA, point("private A")); err != nil {
			t.Fatal(err)
		}
		if err := second.Upsert(b, scopeB, point("private B")); err != nil {
			t.Fatal(err)
		}
		checkSeed()
	case "outage":
		checkSeed()
		err := first.Upsert(a, scopeA, point("failed overwrite"))
		if !statusIs(err, http.StatusInternalServerError, http.StatusServiceUnavailable) {
			t.Fatalf("strong write must fail while the write leader is offline, got %v", err)
		}
		t.Logf("strong write during outage: %v", err)
		checkSeed()
	case "recovery":
		checkSeed()
		if err := first.Upsert(a, scopeA, point("updated A")); err != nil {
			t.Fatal(err)
		}
		check(second, a, scopeA, "updated A")
		if err := second.Delete(a, scopeA, []string{id}); err != nil {
			t.Fatal(err)
		}
		check(first, a, scopeA, "")
		check(first, b, scopeB, "private B")
	case "verify":
		for _, store := range []Store{first, second} {
			check(store, a, scopeA, "")
			check(store, b, scopeB, "private B")
		}
	default:
		t.Fatalf("unknown Qdrant cluster test phase %q", phase)
	}
}
