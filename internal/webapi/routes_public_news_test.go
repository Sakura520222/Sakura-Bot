// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestPublicNewsWithoutOriginalWiki(t *testing.T) {
	server := New(Deps{
		Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"),
		Logger: webTestLogger(), ControlPlane: true,
	})
	response := webTestResponse(t, server, http.MethodGet, publicNewsFeedPath, "", "", http.StatusOK)
	var batch struct {
		Items      []json.RawMessage `json:"items"`
		HasMore    bool              `json:"has_more"`
		NextCursor *string           `json:"next_cursor"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if batch.Items == nil || len(batch.Items) != 0 || batch.HasMore || batch.NextCursor != nil {
		t.Fatalf("expected an empty news feed, got %s", response.Body)
	}
	if response.Header().Get("ETag") == "" {
		t.Fatal("news feed did not pass through the public Wiki read middleware")
	}
	webTestResponse(t, server, http.MethodGet, publicNewsFeedPath+"?mode=invalid", "", "", http.StatusUnprocessableEntity)
	webTestResponse(t, server, http.MethodGet, publicNewsFeedPath+"?cursor=invalid", "", "", http.StatusBadRequest)
	if !IsPublicWikiReadRequest(http.MethodHead, publicNewsFeedPath) || IsPublicWikiReadRequest(http.MethodPost, publicNewsFeedPath) || IsPublicWikiReadRequest(http.MethodGet, publicNewsFeedPath+"/drafts") {
		t.Fatal("news public allowlist must match reads on the exact feed path")
	}
}
