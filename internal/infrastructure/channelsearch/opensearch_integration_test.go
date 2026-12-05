// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package channelsearch

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// The opt-in endpoint must point to a disposable OpenSearch instance. Fixture
// mappings, aliases, external versions, and tokenization are exercised there.
func TestOpenSearchLiveChannelIndex(t *testing.T) {
	endpoint := strings.TrimSpace(os.Getenv("CHANNEL_INDEX_OPENSEARCH_TEST_URL"))
	if endpoint == "" {
		t.Skip("CHANNEL_INDEX_OPENSEARCH_TEST_URL is not configured")
	}
	index, err := NewOpenSearch(endpoint, "sakura-fixture-"+database.NewUUIDv7Hex(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	first := time.Date(2026, 11, 30, 23, 55, 0, 0, time.UTC).Unix()
	second := first + 600
	for _, stamp := range []int64{first, second} {
		if err := index.EnsurePartition(ctx, stamp); err != nil {
			t.Fatalf("create monthly index: %v", err)
		}
		name, _ := index.names(stamp)
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			var ack struct{ Acknowledged bool }
			if err := index.request(cleanup, http.MethodDelete, "/"+name, "application/json", nil, &ack); err != nil || !ack.Acknowledged {
				t.Errorf("clean fixture index: %v", err)
			}
		})
	}
	alpha := Scope{TenantID: "tenant-a", CommunityID: "community", AssetID: "asset", Generation: 20}
	beta := Scope{TenantID: "tenant-b", CommunityID: "community", AssetID: "asset", Generation: 20}
	old := alpha
	old.Generation = 19
	write := func(scope Scope, docs ...Document) {
		t.Helper()
		for i := range docs {
			docs[i].Scope = scope
		}
		tenantCtx := tenant.WithContext(ctx, tenant.Context{TenantID: scope.TenantID, CommunityID: scope.CommunityID})
		if err := index.Write(tenantCtx, scope, docs); err != nil {
			t.Fatal(err)
		}
	}
	write(alpha,
		Document{Reference: Reference{MessageID: 11, Revision: 1}, PublishedAt: first, Text: "流萤频道搜索", Handles: []string{"@Sakura"}},
		Document{Reference: Reference{MessageID: 12, Revision: 2}, PublishedAt: second, Text: "频道搜索次月"})
	write(beta, Document{Reference: Reference{MessageID: 11, Revision: 1}, PublishedAt: first, Text: "流萤频道搜索", Handles: []string{"@Sakura"}})
	write(old, Document{Reference: Reference{MessageID: 11, Revision: 1}, PublishedAt: first, Text: "流萤频道搜索", Handles: []string{"@Sakura"}})
	refresh := func() {
		t.Helper()
		var result map[string]any
		if err := index.request(ctx, http.MethodPost, "/"+index.prefix+"-read/_refresh", "application/json", nil, &result); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	hits, err := index.SearchPublished(ctx, []Scope{alpha}, "@SAKURA", 10)
	if err != nil || len(hits) != 1 || hits[0].Scope != alpha || hits[0].MessageID != 11 {
		t.Fatalf("published index exposed a different tenant or generation: %v %v", hits, err)
	}
	alphaCtx := tenant.WithContext(ctx, tenant.Context{TenantID: alpha.TenantID, CommunityID: alpha.CommunityID})
	hits, err = index.Search(alphaCtx, alpha, `"频道搜索"`, 10)
	if err != nil || len(hits) != 2 {
		t.Fatalf("CJK phrase did not match both monthly partitions: %v %v", hits, err)
	}
	write(alpha, Document{Reference: Reference{MessageID: 11, Revision: 3}, PublishedAt: first, Deleted: true})
	write(alpha, Document{Reference: Reference{MessageID: 11, Revision: 1}, PublishedAt: first, Text: "流萤频道搜索", Handles: []string{"@Sakura"}})
	refresh()
	hits, err = index.SearchPublished(ctx, []Scope{alpha}, "@sakura", 10)
	if err != nil || len(hits) != 0 {
		t.Fatalf("older import resurrected a deleted message: %v %v", hits, err)
	}
}
