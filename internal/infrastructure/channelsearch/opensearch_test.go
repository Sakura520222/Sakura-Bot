// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package channelsearch

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestOpenSearchScopedReferencesAndTombstones(t *testing.T) {
	scope := Scope{TenantID: "tenant", CommunityID: "community", AssetID: "asset", Generation: 515}
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: scope.TenantID})
	ref := Reference{Scope: scope, MessageID: 744, Revision: 12}
	postTime := time.Date(2026, 11, 30, 23, 59, 59, 0, time.UTC).Unix()
	var crossScope atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		switch r.URL.Path {
		case "/sakura-index-2026-11":
			if r.Method != http.MethodPut || !strings.Contains(string(payload), `"analyzer":"cjk"`) || !strings.Contains(string(payload), `"sakura-index-write-2026-11"`) {
				t.Errorf("unexpected partition request %s %s", r.Method, payload)
			}
			_, _ = io.WriteString(w, `{"acknowledged":true}`)
		case "/_bulk":
			if r.URL.Query().Get("require_alias") != "true" || !strings.Contains(string(payload), `"version_type":"external"`) ||
				!strings.Contains(string(payload), `"_index":"sakura-index-write-2026-11"`) || !strings.Contains(string(payload), `"deleted":true`) ||
				!strings.Contains(string(payload), `"scope_key":"`+scope.key()+`"`) || strings.Contains(string(payload), "previously deleted text") {
				t.Errorf("unexpected bulk action %s %s", r.URL, payload)
			}
			_, _ = io.WriteString(w, `{"items":[{"index":{"status":409,"error":{"type":"version_conflict_engine_exception"}}}]}`)
		case "/sakura-index-read/_search":
			filters := []string{`"tenant_id":"tenant"`, `"community_id":"community"`, `"asset_id":"asset"`, `"generation":515`}
			if strings.Contains(string(payload), `"scope_key"`) {
				filters = []string{`"scope_key":["` + scope.key() + `"]`}
			}
			for _, required := range append(filters, `"deleted":false`, `"handles":"@testchannel"`) {
				if !strings.Contains(string(payload), required) {
					t.Errorf("missing scoped filter %s in %s", required, payload)
				}
			}
			if r.URL.Query().Get("allow_partial_search_results") != "false" {
				t.Error("partial results are enabled")
			}
			result := ref
			if crossScope.Load() {
				result.Generation = 510
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"hits": map[string]any{"hits": []map[string]any{{"_id": result.documentID(), "_source": result}}}})
		default:
			t.Errorf("unexpected index call %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	index, err := NewOpenSearch(srv.URL, "sakura-index", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = index.EnsurePartition(ctx, postTime); err != nil {
		t.Fatal(err)
	}
	doc := Document{Reference: ref, PublishedAt: postTime, Deleted: true, Text: "previously deleted text"}
	if err = index.Write(ctx, scope, []Document{doc}); err != nil {
		t.Fatal(err)
	}
	hits, err := index.Search(ctx, scope, "@TestChannel", 10)
	if err != nil || len(hits) != 1 || hits[0] != ref {
		t.Fatalf("scoped hit=%v err=%v", hits, err)
	}
	hits, err = index.SearchPublished(t.Context(), []Scope{scope, scope}, "@TestChannel", 10)
	if err != nil || len(hits) != 1 || hits[0] != ref {
		t.Fatalf("published candidate=%v err=%v", hits, err)
	}
	crossScope.Store(true)
	if hits, err = index.Search(ctx, scope, "@TestChannel", 10); err == nil || len(hits) != 0 {
		t.Fatal("search accepted an earlier enrollment generation")
	}
	if hits, err = index.SearchPublished(t.Context(), []Scope{scope}, "@TestChannel", 10); err == nil || len(hits) != 0 {
		t.Fatal("published search accepted an earlier enrollment generation")
	}
}

func TestOpenSearchReusesOnlyVerifiedPartitionAliases(t *testing.T) {
	var aliasReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sakura-index-2026-12":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"type":"resource_already_exists_exception"}}`)
		case "/sakura-index-2026-12/_alias":
			if aliasReads.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"sakura-index-2026-12":{"aliases":{"sakura-index-write-2026-12":{"is_write_index":true}}}}`)
				return
			}
			_, _ = io.WriteString(w, `{"sakura-index-2026-12":{"aliases":{"sakura-index-read":{},"sakura-index-write-2026-12":{"is_write_index":true}}}}`)
		case "/_bulk":
			_, _ = io.WriteString(w, `{"items":[{"index":{"status":404,"error":{"type":"index_not_found_exception"}}}]}`)
		default:
			t.Errorf("unexpected index call %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	idx, err := NewOpenSearch(srv.URL, "sakura-index", "", "")
	if err != nil {
		t.Fatal(err)
	}
	when := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix()
	if err := idx.EnsurePartition(t.Context(), when); err == nil {
		t.Fatal("an existing partition without the read alias was accepted")
	}
	for range 2 {
		if err := idx.EnsurePartition(t.Context(), when); err != nil {
			t.Fatal(err)
		}
	}
	if aliasReads.Load() != 2 {
		t.Fatalf("expected a cached verified alias, got %d reads", aliasReads.Load())
	}
	scope := Scope{TenantID: "tenant", CommunityID: "community", AssetID: "asset", Generation: 515}
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: scope.TenantID})
	doc := Document{Reference: Reference{Scope: scope, MessageID: 3, Revision: 4}, PublishedAt: when, Text: "example"}
	if err := idx.Write(ctx, scope, []Document{doc}); err == nil {
		t.Fatal("a missing write alias reported successful delivery")
	}
	if err := idx.EnsurePartition(ctx, when); err != nil || aliasReads.Load() != 3 {
		t.Fatalf("a failed batch did not invalidate the cached alias, reads=%d err=%v", aliasReads.Load(), err)
	}
}
