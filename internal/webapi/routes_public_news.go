// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"net/http"

	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

const publicNewsFeedPath = "/api/public/wiki/news"

func (s *Server) registerPublicNewsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+publicNewsFeedPath, s.publicNewsFeed)
	mux.HandleFunc("GET "+publicNewsContributionsPath, s.publicNewsContributions)
	mux.HandleFunc("GET "+publicChannelSearchPath, s.publicChannelSearch)
}

func (s *Server) publicNewsFeed(w http.ResponseWriter, r *http.Request) {
	// Keep the original feed order independent of the channel contribution directory.
	if s.deps.WikiReader != nil {
		s.requirePublicWiki(s.publicWikiFeed)(w, r)
		return
	}
	opts, valid := publicWikiFeedOptions(w, r)
	if !valid {
		return
	}
	if opts.Cursor != "" {
		s.wikiResponse(w, nil, wiki.ErrInvalidCursor, false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":       []map[string]any{},
		"has_more":    false,
		"next_cursor": nil,
		"terms":       []string{},
	})
}
