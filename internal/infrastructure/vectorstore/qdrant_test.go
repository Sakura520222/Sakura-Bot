// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package vectorstore

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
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
