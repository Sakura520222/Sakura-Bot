// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package vectorstore

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// TestQdrantHNSWFilteredRecall uses a single disposable Qdrant 1.18 peer. Its
// separate opt-in URL must identify an isolated test service, never production.
func TestQdrantHNSWFilteredRecall(t *testing.T) {
	endpoint := os.Getenv("QDRANT_HNSW_TEST_URL")
	if endpoint == "" {
		t.Skip("QDRANT_HNSW_TEST_URL is not configured for a disposable Qdrant instance")
	}
	apiKey := os.Getenv("QDRANT_HNSW_TEST_API_KEY")
	q, err := NewQdrant(endpoint, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	exact, err := NewQdrantWithSearchOptions(endpoint, apiKey, SearchOptions{Exact: true})
	if err != nil {
		t.Fatal(err)
	}

	const (
		dimension         = 1024
		topK              = 10
		numQueries        = 12
		fullScanThreshold = 10 // KiB, the Qdrant 1.18 minimum for this fixture.
		seedBatch         = 128
		targetCount       = 6144
		totalCount        = 8192
	)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	model := Model{ID: "hnsw-fixture-" + database.NewUUIDv7Hex(), Dimension: dimension}
	path := collectionPath(model)
	name := strings.TrimPrefix(path, "/collections/")
	if err := q.call(ctx, http.MethodPut, path, map[string]any{
		"vectors":                  map[string]any{"size": dimension, "distance": "Cosine", "on_disk": true},
		"on_disk_payload":          true,
		"shard_number":             1,
		"replication_factor":       1,
		"write_consistency_factor": 1,
		"hnsw_config": map[string]any{
			"m": 16, "ef_construct": 100, "full_scan_threshold": fullScanThreshold,
			"on_disk": true, "max_indexing_threads": 1,
		},
		"optimizers_config": map[string]any{
			"indexing_threshold": 0, "default_segment_number": 1, "max_optimization_threads": 1,
		},
	}, nil); err != nil {
		t.Fatalf("create fixture collection: %v", err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := q.call(cleanup, http.MethodDelete, path, nil, nil); err != nil {
			t.Errorf("delete fixture collection %s: %v", name, err)
		}
	})
	rng := rand.New(rand.NewPCG(9341, 12017))
	queries := make([][]float32, numQueries)
	for i := range queries {
		queries[i] = make([]float32, dimension)
		for j := range queries[i] {
			queries[i][j] = 2*rng.Float32() - 1
		}
		queries[i] = normalizedVector(queries[i])
	}
	vector := func(i int) []float32 {
		v := make([]float32, dimension)
		center := queries[i%numQueries]
		for j := range v {
			v[j] = center[j] + (2*rng.Float32()-1)*0.04
		}
		return v
	}

	type cohort struct {
		name   string
		ctx    context.Context
		scope  Scope
		count  int
		decoys bool
	}
	archive := func(label, tid, cid, asset, generation string, shared bool, count int) cohort {
		t.Helper()
		scopeCtx := tenant.WithContext(ctx, tenant.Context{TenantID: tid})
		chat := tenant.ManagedChat{TenantID: tid, CommunityID: cid, ID: asset}
		create := NewArchiveScope
		if shared {
			create = NewSharedScope
		}
		scope, err := create(scopeCtx, &chat, model, generation)
		if err != nil {
			t.Fatal(err)
		}
		return cohort{name: label, ctx: scopeCtx, scope: scope, count: count, decoys: label != "target"}
	}
	cohorts := []cohort{
		archive("target", "tenant-a", "main-community", "main-chat", "generation-a", false, targetCount),
		archive("foreign-tenant", "tenant-b", "main-community", "main-chat", "generation-a", false, 1536),
		archive("foreign-community", "tenant-a", "other-community", "main-chat", "generation-a", false, 128),
		archive("foreign-chat", "tenant-a", "main-community", "other-chat", "generation-a", false, 128),
		archive("old-generation", "tenant-a", "main-community", "main-chat", "generation-b", false, 128),
		archive("shared", "tenant-a", "main-community", "main-chat", "generation-a", true, 128),
	}
	target := cohorts[0]
	idFor := func(i int) string {
		// Overlap the logical IDs across scopes; point IDs must still differ.
		return fmt.Sprintf("shared-document-%05d", i)
	}
	// Initialize all actual adapter payload indexes before bulk seeding starts.
	if err := q.Upsert(target.ctx, target.scope, []Point{{ID: idFor(0), Text: target.name, Vector: vector(0)}}); err != nil {
		t.Fatalf("initialize indexed payload fields: %v", err)
	}
	type row struct {
		ID      string        `json:"id"`
		Vector  []float32     `json:"vector"`
		Payload qdrantPayload `json:"payload"`
	}
	seedStarted := time.Now()
	for _, c := range cohorts {
		first := 0
		if !c.decoys {
			first = 1
		}
		for start := first; start < c.count; start += seedBatch {
			end := min(start+seedBatch, c.count)
			rows := make([]row, 0, end-start)
			for i := start; i < end; i++ {
				id := idFor(i)
				p := scopePayload(c.scope)
				p.ID, p.Text = id, c.name
				var v []float32
				if c.decoys && i < numQueries {
					// Every wrong scope has an exact near neighbor for each query.
					v = queries[i]
				} else {
					v = normalizedVector(vector(i))
				}
				rows = append(rows, row{ID: c.scope.pointID(id), Vector: v, Payload: p})
			}
			if err := q.mutate(ctx, http.MethodPut, path+"/points?wait=true&ordering=strong", map[string]any{"points": rows}); err != nil {
				t.Fatalf("seed cohort %s starting at %d: %v", c.name, start, err)
			}
		}
	}
	t.Logf("seeded %d vectors in %s", totalCount, time.Since(seedStarted).Round(time.Millisecond))
	if err := q.call(ctx, http.MethodPatch, path, map[string]any{
		"optimizers_config": map[string]int{"indexing_threshold": 1024},
	}, nil); err != nil {
		t.Fatalf("enable fixture graph indexing: %v", err)
	}
	indexCtx, stopIndex := context.WithTimeout(ctx, 90*time.Second)
	defer stopIndex()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var metadata struct {
		Status              string          `json:"status"`
		OptimizerStatus     json.RawMessage `json:"optimizer_status"`
		IndexedVectorsCount int             `json:"indexed_vectors_count"`
		Configuration       struct {
			HNSW struct {
				FullScanThreshold int `json:"full_scan_threshold"`
			} `json:"hnsw_config"`
		} `json:"config"`
	}
	indexStarted := time.Now()
	for {
		err := q.call(indexCtx, http.MethodGet, path, nil, &metadata)
		if err == nil && metadata.Status == "green" && string(metadata.OptimizerStatus) == `"ok"` &&
			metadata.IndexedVectorsCount >= 9*totalCount/10 {
			break
		}
		select {
		case <-indexCtx.Done():
			t.Fatalf("graph unavailable after %s: status=%s optimizer=%s indexed=%d error=%v",
				time.Since(indexStarted).Round(time.Millisecond), metadata.Status, metadata.OptimizerStatus, metadata.IndexedVectorsCount, err)
		case <-ticker.C:
		}
	}
	if metadata.Configuration.HNSW.FullScanThreshold != fullScanThreshold {
		t.Fatalf("fixture full-scan threshold = %d", metadata.Configuration.HNSW.FullScanThreshold)
	}
	t.Logf("collection indexed %d/%d vectors in %s", metadata.IndexedVectorsCount, totalCount, time.Since(indexStarted).Round(time.Millisecond))

	for _, c := range cohorts {
		var count struct{ Count int }
		if err := q.call(ctx, http.MethodPost, path+"/points/count", map[string]any{
			"filter": scopeFilter(c.scope), "exact": true,
		}, &count); err != nil || count.Count != c.count {
			t.Fatalf("scope %s count=%d want=%d: %v", c.name, count.Count, c.count, err)
		}
		if c.decoys {
			got, err := exact.Search(c.ctx, c.scope, queries[0], 1)
			if err != nil || len(got) != 1 || got[0].ID != idFor(0) || got[0].Score < 0.999 || got[0].Text != c.name {
				t.Fatalf("missing ineligible exact neighbor for %s: %+v %v", c.name, got, err)
			}
		}
	}

	before := readHNSWFixtureCounters(t, q, ctx, name)
	var annTimes, exactTimes []time.Duration
	matched := 0
	for _, query := range queries {
		start := time.Now()
		approximate, err := q.Search(target.ctx, target.scope, query, topK)
		annTimes = append(annTimes, time.Since(start))
		if err != nil || len(approximate) != topK {
			t.Fatalf("filtered approximate search: hits=%d err=%v", len(approximate), err)
		}
		start = time.Now()
		baseline, err := exact.Search(target.ctx, target.scope, query, topK)
		exactTimes = append(exactTimes, time.Since(start))
		if err != nil || len(baseline) != topK {
			t.Fatalf("filtered exact search: hits=%d err=%v", len(baseline), err)
		}
		exactIDs := make(map[string]bool, topK)
		for _, hit := range baseline {
			if hit.Text != target.name || exactIDs[hit.ID] {
				t.Fatalf("invalid exact scoped hit: %+v", hit)
			}
			exactIDs[hit.ID] = true
		}
		seen := make(map[string]bool, topK)
		for _, hit := range approximate {
			if hit.Text != target.name || seen[hit.ID] {
				t.Fatalf("invalid approximate scoped hit: %+v", hit)
			}
			seen[hit.ID] = true
			if exactIDs[hit.ID] {
				matched++
			}
		}
	}
	after := readHNSWFixtureCounters(t, q, ctx, name)
	if after.graph-before.graph < numQueries || after.exact-before.exact < numQueries {
		t.Fatalf("did not observe both search paths in the measured workload: before=%+v after=%+v", before, after)
	}
	slices.Sort(annTimes)
	slices.Sort(exactTimes)
	rank95 := (95*numQueries+99)/100 - 1
	recall := float64(matched) / (numQueries * topK)
	t.Logf("filtered recall@%d %.3f over %d queries; p95 ANN=%s exact=%s; graph=%d exact=%d",
		topK, recall, numQueries, annTimes[rank95], exactTimes[rank95], after.graph-before.graph, after.exact-before.exact)
	if recall < 0.80 {
		t.Fatalf("filtered recall@%d %.3f is below fixture floor 0.80", topK, recall)
	}
}

type hnswFixtureCounters struct {
	graph, exact int
}

func readHNSWFixtureCounters(t *testing.T, q *Qdrant, ctx context.Context, name string) hnswFixtureCounters {
	t.Helper()
	type stats struct{ Count int }
	var telemetry struct {
		Collections struct {
			Items []struct {
				ID     string
				Shards []struct {
					Local struct {
						Segments []struct {
							Searches []struct {
								Graph stats `json:"filtered_large_cardinality"`
								Exact stats `json:"filtered_exact"`
							} `json:"vector_index_searches"`
						}
					}
				}
			} `json:"collections"`
		}
	}
	if err := q.call(ctx, http.MethodGet, "/telemetry?details_level=4", nil, &telemetry); err != nil {
		t.Fatalf("read fixture planner counters: %v", err)
	}
	for _, collection := range telemetry.Collections.Items {
		if collection.ID != name {
			continue
		}
		var out hnswFixtureCounters
		for _, shard := range collection.Shards {
			for _, segment := range shard.Local.Segments {
				for _, stats := range segment.Searches {
					// In Qdrant 1.18 the large-cardinality counter is only
					// advanced when filtered search dispatches to the graph.
					out.graph += stats.Graph.Count
					out.exact += stats.Exact.Count
				}
			}
		}
		return out
	}
	t.Fatalf("fixture collection %q missing from Qdrant telemetry", name)
	return hnswFixtureCounters{}
}
