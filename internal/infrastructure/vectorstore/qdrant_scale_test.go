package vectorstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

const readyScaleSchema = `{"status":"ok","result":{"config":{"params":{"vectors":{"size":2,"distance":"Cosine","on_disk":false}}},"points_count":15,"payload_schema":{"tenant_id":{"data_type":"keyword"},"community_id":{"data_type":"keyword"},"managed_chat_id":{"data_type":"keyword"},"visibility":{"data_type":"keyword"}}}}`
const scaleWriteAck = `{"status":"ok","result":{"status":"completed"}}`

func TestQdrantSearchPlannerKeepsScope(t *testing.T) {
	model := Model{ID: "fixture", Dimension: 2}
	ctx, scope := scopedChat(t, "tenant-a", "community", "asset", model)
	for _, tc := range []struct {
		name    string
		options SearchOptions
		ef      int
	}{
		{"default", SearchOptions{}, 128}, {"tuned", SearchOptions{HNSWEF: 256}, 256}, {"oracle", SearchOptions{Exact: true}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, readyScaleSchema)
					return
				}
				var body struct {
					Filter qdrantFilter
					Params struct {
						Exact *bool
						EF    *int `json:"hnsw_ef"`
						ACORN *struct {
							Enable         bool
							MaxSelectivity float64 `json:"max_selectivity"`
						}
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				if body.Params.Exact == nil || *body.Params.Exact != tc.options.Exact {
					t.Error("wrong search mode")
				}
				if tc.ef == 0 && body.Params.EF != nil || tc.ef != 0 && (body.Params.EF == nil || *body.Params.EF != tc.ef) {
					t.Error("wrong HNSW effort")
				}
				acorn := body.Params.ACORN
				if tc.options.Exact && acorn != nil || !tc.options.Exact && (acorn == nil || !acorn.Enable || acorn.MaxSelectivity != 1) {
					t.Error("wrong ACORN search policy")
				}
				got := map[string]string{}
				for _, c := range body.Filter.Must {
					got[c.Key] = c.Match["value"]
				}
				if len(got) != 4 || got["tenant_id"] != "tenant-a" || got["community_id"] != "community" || got["managed_chat_id"] != "asset" || got["visibility"] != "private" || r.URL.Query().Get("consistency") != "quorum" {
					t.Error("missing scope or quorum")
				}
				_, _ = io.WriteString(w, `{"status":"ok","result":{"points":[]}}`)
			}))
			defer server.Close()
			q, err := NewQdrantWithSearchOptions(server.URL, "", tc.options)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = q.Search(ctx, scope, []float32{1, 0}, 1); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, ef := range []int{-1, maxHNSWEF + 1} {
		if _, err := NewQdrantWithSearchOptions("http://localhost", "", SearchOptions{HNSWEF: ef}); err == nil {
			t.Fatalf("accepted invalid ef=%d", ef)
		}
	}
}

func TestQdrantSchemaCacheCoalescesAndExpires(t *testing.T) {
	model := Model{ID: "model-a", Dimension: 2}
	ctx, scope := scopedChat(t, "tenant", "group", "asset", model)
	_, other := scopedChat(t, "tenant", "group", "asset", Model{ID: "model-b", Dimension: 2})
	path := collectionPath(model)
	started, release := make(chan struct{}), make(chan struct{})
	var reads, writes atomic.Int32
	var invalid atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == path:
			if reads.Add(1) == 1 {
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			if invalid.Load() {
				_, _ = io.WriteString(w, `{"status":"ok","result":{"config":{"params":{"vectors":{"size":23,"distance":"Dot"}}}}}`)
				return
			}
			_, _ = io.WriteString(w, readyScaleSchema)
		case r.Method == "GET" && r.URL.Path == collectionPath(other.model):
			_, _ = io.WriteString(w, readyScaleSchema)
		case r.Method == "PUT" && slices.Contains([]string{path + "/points", collectionPath(other.model) + "/points"}, r.URL.Path):
			writes.Add(1)
			_, _ = io.WriteString(w, scaleWriteAck)
		default:
			t.Errorf("unexpected reconfiguration of an existing collection: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	q, err := NewQdrant(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	points := []Point{{ID: "one", Text: "one", Vector: []float32{1, 0}}}
	write := func(c context.Context, scope Scope) error { return q.Upsert(c, scope, points) }
	results := make(chan error, 12)
	for range 12 {
		go func() { results <- write(ctx, scope) }()
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("verification did not start")
	}
	timeout, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := write(timeout, other); err != nil {
		t.Fatal("an unrelated collection was blocked", err)
	}
	short, stop := context.WithTimeout(ctx, 10*time.Millisecond)
	defer stop()
	if err := write(short, scope); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("waiter cancellation", err)
	}
	close(release)
	for range 12 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if reads.Load() != 1 || writes.Load() != 13 {
		t.Fatalf("reads=%d writes=%d", reads.Load(), writes.Load())
	}
	q.schemaMu.Lock()
	q.schemas[path].expires = time.Now().Add(-time.Second)
	q.schemaMu.Unlock()
	invalid.Store(true)
	if err = write(ctx, scope); err == nil || writes.Load() != 13 {
		t.Fatalf("incompatible replacement accepted: %v", err)
	}
	invalid.Store(false)
	if err = write(ctx, scope); err != nil || reads.Load() != 3 {
		t.Fatal("failed metadata check was cached", err, reads.Load())
	}
}

func TestQdrantRefusesLiveCollectionWithoutScopeIndex(t *testing.T) {
	ctx, scope := scopedChat(t, "tenant", "group", "asset", Model{ID: "fixture", Dimension: 2})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("live collection was mutated: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		_, _ = io.WriteString(w, `{"status":"ok","result":{"config":{"params":{"vectors":{"size":2,"distance":"Cosine"}}},"points_count":27,"payload_schema":{}}}`)
	}))
	defer server.Close()
	q, err := NewQdrant(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = q.Upsert(ctx, scope, []Point{{ID: "x", Text: "x", Vector: []float32{1, 0}}}); err == nil {
		t.Fatal("live collection with missing scope indexes accepted")
	}
}

func TestQdrantSchemaCacheIsBounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, readyScaleSchema) }))
	defer server.Close()
	q, err := NewQdrant(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= maxCachedCollections; i++ {
		m := Model{ID: fmt.Sprintf("fixture-%d", i), Dimension: 2}
		if _, err = q.ensureCollection(t.Context(), collectionPath(m), m, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(q.schemas) != maxCachedCollections {
		t.Fatalf("cache size=%d", len(q.schemas))
	}
}

func TestQdrantReadOnlySchemaChecks(t *testing.T) {
	ctx, scope := scopedChat(t, "tenant", "group", "asset", Model{ID: "fixture", Dimension: 2})
	var incompatible atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("cold search attempted mutation or queried incompatible collection: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		if !incompatible.Load() {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"status":"ok","result":{"config":{"params":{"vectors":{"size":2,"distance":"Euclid"}}}}}`)
	}))
	defer server.Close()
	q, err := NewQdrant(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	hits, err := q.Search(ctx, scope, []float32{0, 1}, 1)
	if err != nil || len(hits) != 0 {
		t.Fatal("read of absent collection", hits, err)
	}
	incompatible.Store(true)
	if _, err = q.Search(ctx, scope, []float32{0, 1}, 1); err == nil {
		t.Fatal("accepted an incompatible distance metric")
	}
}

func TestQdrantRecreatesMissingCachedCollection(t *testing.T) {
	ctx, scope := scopedChat(t, "tenant", "group", "asset", Model{ID: "fixture", Dimension: 2})
	path := collectionPath(scope.model)
	var present atomic.Bool
	present.Store(true)
	var creates, metadata, writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == path:
			metadata.Add(1)
			if !present.Load() {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, readyScaleSchema)
		case r.Method == http.MethodPut && r.URL.Path == path:
			creates.Add(1)
			present.Store(true)
			_, _ = io.WriteString(w, `{"status":"ok","result":true}`)
		case r.Method == http.MethodPut && r.URL.Path == path+"/points":
			if !present.Load() {
				http.NotFound(w, r)
				return
			}
			writes.Add(1)
			_, _ = io.WriteString(w, scaleWriteAck)
		default:
			t.Errorf("unexpected operation %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	q, err := NewQdrant(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	p := []Point{{ID: "x", Text: "x", Vector: []float32{0, 1}}}
	if err = q.Upsert(ctx, scope, p); err != nil {
		t.Fatal(err)
	}
	present.Store(false)
	if err = q.Upsert(ctx, scope, p); err != nil {
		t.Fatal(err)
	}
	if metadata.Load() != 3 || creates.Load() != 1 || writes.Load() != 2 {
		t.Fatalf("metadata=%d creates=%d writes=%d", metadata.Load(), creates.Load(), writes.Load())
	}
}
