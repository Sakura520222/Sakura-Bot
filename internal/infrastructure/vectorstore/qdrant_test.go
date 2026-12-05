// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package vectorstore

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestQdrantCollectionInfoRecoversAfterCreation(t *testing.T) {
	const collectionInfo = `{"status":"ok","result":{
		"config":{"params":{"vectors":{"size":2,"distance":"Cosine"}}},
		"payload_schema":{"tenant_id":{"data_type":"keyword"},"community_id":{"data_type":"keyword"},
			"managed_chat_id":{"data_type":"keyword"},"visibility":{"data_type":"keyword"}}
	}}`
	for _, tc := range []struct {
		name         string
		createStatus int
	}{
		{"created", http.StatusOK},
		{"created_by_another_client", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := Model{ID: "fixture", Dimension: 2}
			ctx, scope := scopedChat(t, "tenant-a", "community", "chat", model)
			path := collectionPath(model)
			var reads, creates, writes atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == path:
					switch reads.Add(1) {
					case 1, 2:
						w.WriteHeader(http.StatusNotFound)
					case 3:
						w.WriteHeader(http.StatusInternalServerError)
					default:
						_, _ = io.WriteString(w, collectionInfo)
					}
				case r.Method == http.MethodPut && r.URL.Path == path:
					creates.Add(1)
					var request struct {
						Vectors struct {
							OnDisk   bool   `json:"on_disk"`
							Size     int    `json:"size"`
							Distance string `json:"distance"`
						} `json:"vectors"`
						HNSW struct {
							OnDisk bool `json:"on_disk"`
						} `json:"hnsw_config"`
						OnDiskPayload bool `json:"on_disk_payload"`
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.Vectors.OnDisk || request.Vectors.Size != model.Dimension || request.Vectors.Distance != "Cosine" || !request.HNSW.OnDisk || !request.OnDiskPayload {
						t.Error("new collection did not request the expected disk-backed storage", err)
					}
					w.WriteHeader(tc.createStatus)
					_, _ = io.WriteString(w, `{"status":"ok","result":true}`)
				case r.Method == http.MethodPut && r.URL.Path == path+"/points":
					if reads.Load() != 4 {
						t.Error("point write preceded a successful collection read")
					}
					writes.Add(1)
					_, _ = io.WriteString(w, `{"status":"ok","result":{"status":"completed"}}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			q, err := NewQdrant(upstream.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			if err = q.Upsert(ctx, scope, []Point{{ID: "document", Text: "fixture", Vector: []float32{1, 0}}}); err != nil {
				t.Fatalf("temporary collection status prevented the write: %v", err)
			}
			if creates.Load() != 1 || writes.Load() != 1 {
				t.Fatalf("want one collection creation and one point write, got %d and %d", creates.Load(), writes.Load())
			}
		})
	}
}

func TestQdrantCollectionInfoFailureSkipsWrites(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		wantRetry bool
	}{
		{"persistent_unavailable", http.StatusServiceUnavailable, true},
		{"unauthorized", http.StatusUnauthorized, false},
		{"forbidden", http.StatusForbidden, false},
		{"wrong_dimension", http.StatusOK, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := Model{ID: "fixture", Dimension: 2}
			ctx, scope := scopedChat(t, "tenant-a", "community", "chat", model)
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			var reads atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != collectionPath(model) {
					t.Errorf("unexpected request after collection info failure: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				reads.Add(1)
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_, _ = io.WriteString(w, `{"status":"ok","result":{"config":{"params":{"vectors":{"size":3,"distance":"Cosine"}}}}}`)
				}
			}))
			defer upstream.Close()
			q, err := NewQdrant(upstream.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			err = q.Upsert(ctx, scope, []Point{{ID: "document", Text: "fixture", Vector: []float32{1, 0}}})
			if tc.status == http.StatusOK {
				if err == nil || err.Error() != "incompatible Qdrant collection schema" {
					t.Fatalf("want a collection schema error, got %v", err)
				}
			} else if !statusIs(err, tc.status) {
				t.Fatalf("want status %d from collection info, got %v", tc.status, err)
			}
			if got := reads.Load(); got == 0 || (got > 1) != tc.wantRetry {
				t.Fatalf("unexpected collection info attempt count: %d", got)
			}
		})
	}
}

func TestQdrantRejectsPointOutsideScope(t *testing.T) {
	model := Model{ID: "fixture", Dimension: 2}
	ctx, scope := scopedChat(t, "tenant-a", "community", "chat", model)
	_, foreign := scopedChat(t, "tenant-b", "community", "chat", model)
	payload := scopePayload(foreign)
	payload.ID = "other-document"
	payload.Text = "other tenant text"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, readyScaleSchema)
			return
		}
		var request struct {
			Filter qdrantFilter `json:"filter"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		found := make(map[string]string)
		for _, condition := range request.Filter.Must {
			found[condition.Key] = condition.Match["value"]
		}
		if found["tenant_id"] != "tenant-a" || found["community_id"] != "community" ||
			found["managed_chat_id"] != "chat" || found["visibility"] != "private" {
			t.Error("Qdrant request did not filter on the complete scope")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"result": map[string]any{"points": []any{map[string]any{
				"id": foreign.pointID(payload.ID), "score": 1, "payload": payload,
			}}},
		})
	}))
	defer upstream.Close()
	qdrant, err := NewQdrant(upstream.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if results, err := qdrant.Search(ctx, scope, []float32{1, 0}, 1); err == nil || len(results) != 0 {
		t.Fatal("Qdrant result was returned to an unauthorized scope")
	}
}

func TestQdrantClearArchiveIsolation(t *testing.T) {
	model := Model{ID: "model", Dimension: 2}
	ctx, scope := scopedChat(t, "t", "c", "a", model)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Filter qdrantFilter `json:"filter"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		want := map[string]string{"tenant_id": "t", "community_id": "c", "managed_chat_id": "a", "visibility": "private.archive.generation"}
		for _, cond := range body.Filter.Must {
			if cond.Match["value"] != want[cond.Key] {
				t.Errorf("unexpected scope field %q", cond.Key)
			}
			delete(want, cond.Key)
		}
		if len(want) != 0 {
			t.Errorf("missing scope fields: %v", want)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "result": map[string]string{"status": "completed"}})
	}))
	defer upstream.Close()
	q, err := NewQdrant(upstream.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = q.ClearArchive(ctx, scope); err == nil {
		t.Fatal("manual vectors accepted for bulk clear")
	}
	archive, err := NewArchiveScope(ctx, &tenant.ManagedChat{ID: "a", TenantID: "t", CommunityID: "c"}, model, "generation")
	if err != nil {
		t.Fatal(err)
	}
	if err = q.ClearArchive(ctx, archive); err != nil {
		t.Fatal(err)
	}
}
