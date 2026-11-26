// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"net/http"
	"strings"
	"testing"
)

func TestWikiSpaceAnonymousReadPaths(t *testing.T) {
	const root = "/api/public/w/city-guide"
	for _, p := range []string{root, root + "/graph", root + "/search", root + "/pages/faq", root + "/pages/faq/citations/2"} {
		for _, m := range []string{http.MethodGet, http.MethodHead} {
			if !IsPublicWikiReadRequest(m, p) {
				t.Errorf("missing read route %s %s", m, p)
			}
		}
		for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
			if IsPublicWikiReadRequest(m, p) {
				t.Errorf("unexpected anonymous method %s %s", m, p)
			}
		}
	}
	for _, p := range []string{"/api/public/w/", root + "/", root + "/edit", root + "/pages//citations/1", root + "/pages/faq/citations/00", root + "/pages/faq/citations/+1", root + "/pages/faq/citations/1/raw", "/api/public/w/" + strings.Repeat("a", 65), "/api/v1/communities/x/wiki-spaces/y/read", "/api/v1/communities/x/wiki-spaces/y/revisions"} {
		if IsPublicWikiReadRequest("GET", p) {
			t.Errorf("unexpected public path %s", p)
		}
	}
}
