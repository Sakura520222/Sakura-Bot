// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package vectorstore

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestQdrantRejectsPointOutsideScope(t *testing.T) {
	model := Model{ID: "fixture", Dimension: 2}
	ctx, scope := scopedChat(t, "tenant-a", "community", "chat", model)
	_, foreign := scopedChat(t, "tenant-b", "community", "chat", model)
	payload := scopePayload(foreign)
	payload.ID = "other-document"
	payload.Text = "other tenant text"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
