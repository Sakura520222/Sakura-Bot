// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
)

var wikiSpaceSlug = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func isPublicWikiSpacePath(path string) bool {
	const base = "/api/public/w/"
	tail, ok := strings.CutPrefix(path, base)
	if !ok {
		return false
	}
	parts := strings.Split(tail, "/")
	valid := func(x string) bool { return len(x) <= 64 && wikiSpaceSlug.MatchString(x) }
	if !valid(parts[0]) {
		return false
	}
	switch len(parts) {
	case 1:
		return true
	case 2:
		return parts[1] == "search" || parts[1] == "graph"
	case 3:
		return parts[1] == "pages" && valid(parts[2])
	case 5:
		if parts[1] != "pages" || !valid(parts[2]) || parts[3] != "citations" || len(parts[4]) > 3 {
			return false
		}
		n, err := strconv.Atoi(parts[4])
		return err == nil && n > 0 && strconv.Itoa(n) == parts[4]
	}
	return false
}

type spacePageLink struct {
	Slug  string `json:"slug"`
	Title string `json:"title"`
}
type spaceCitation struct {
	Label   string `json:"label"`
	Anchor  string `json:"anchor"`
	Excerpt string `json:"excerpt,omitempty"`
}
type spaceArticle struct {
	spacePageLink
	Markdown  string          `json:"markdown"`
	Citations []spaceCitation `json:"citations"`
	Links     []string        `json:"links"`
}
type spaceIndex struct {
	Name  string          `json:"name"`
	Slug  string          `json:"slug"`
	Pages []spacePageLink `json:"pages"`
}

func (s *Server) registerSpaceReader(mux *http.ServeMux) {
	for _, public := range []bool{true, false} {
		base := spaceBase + "/{space}/read"
		if public {
			base = "/api/public/w/{space_slug}"
		}
		for _, suffix := range []string{"", "/search", "/graph", "/pages/{page_slug}", "/pages/{page_slug}/citations/{number}"} {
			mux.HandleFunc("GET "+base+suffix, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Add("Vary", "Cookie")
				w.Header().Add("Vary", "Authorization")
				if public && !isPublicWikiSpacePath(r.URL.Path) {
					http.NotFound(w, r)
					return
				}
				if s.deps.WikiSpaces == nil {
					spaceErr(w, wikispaces.ErrNotFound)
					return
				}
				var v wikispaces.View
				var err error
				opts := wikispaces.ReadOptions{Mode: "index"}
				switch suffix {
				case "/search":
					opts.Mode = "search"
					opts.Query = strings.TrimSpace(r.URL.Query().Get("q"))
					if len(opts.Query) > 512 {
						spaceErr(w, wikispaces.ErrInput)
						return
					}
				case "/graph":
					opts.Mode = "graph"
					opts.Slug = r.URL.Query().Get("topic")
				case "":
				default:
					opts.Mode = "page"
					opts.Slug = r.PathValue("page_slug")
				}
				if public {
					if d, ok := r.Context().Value(domainReaderKey{}).(wikispaces.Domain); ok {
						v, err = s.deps.WikiSpaces.PrivateRead(r.Context(), d.CommunityID, d.SpaceID, opts)
						if errors.Is(err, wikispaces.ErrForbidden) || errors.Is(err, wikispaces.ErrNotFound) {
							v, err = s.deps.WikiSpaces.PublicRead(r.Context(), d.Slug, opts)
						}
					} else {
						v, err = s.deps.WikiSpaces.PublicRead(r.Context(), r.PathValue("space_slug"), opts)
					}
				} else {
					u, ok := UserFromContext(r.Context())
					tc, e := tenant.RequireContext(r.Context())
					if !ok || e != nil || u.CSRFToken == "" || tc.ActorID != u.UserID {
						spaceErr(w, wikispaces.ErrForbidden)
						return
					}
					v, err = s.deps.WikiSpaces.PrivateRead(r.Context(), r.PathValue("community_id"), r.PathValue("space"), opts)
				}
				if err != nil {
					spaceErr(w, err)
					return
				}
				// Construct each response from this request's authorized snapshot. The
				// public ETag middleware hashes the resulting bytes only after this check.
				writeSpaceReader(w, r, v, suffix)
			})
		}
	}
}

func writeSpaceReader(w http.ResponseWriter, r *http.Request, v wikispaces.View, suffix string) {
	visible := make(map[string]bool, len(v.Pages))
	for _, p := range v.Pages {
		visible[p.Slug] = true
	}
	switch suffix {
	case "", "/search":
		out := spaceIndex{Name: v.Space.Name, Slug: v.Space.Slug, Pages: []spacePageLink{}}
		for _, p := range v.Pages {
			out.Pages = append(out.Pages, spacePageLink{p.Slug, p.Title})
		}
		writeJSON(w, 200, out)
	case "/graph":
		nodes := make([]spacePageLink, 0, len(v.Pages))
		for _, p := range v.Pages {
			nodes = append(nodes, spacePageLink{p.Slug, p.Title})
		}
		edges := []wikispaces.Edge{}
		for _, e := range v.Edges {
			if visible[e.From] && visible[e.To] {
				edges = append(edges, e)
			}
		}
		writeJSON(w, 200, struct {
			Nodes []spacePageLink        `json:"nodes"`
			Edges []wikispaces.Edge      `json:"edges"`
			Topic *wikispaces.GraphTopic `json:"topic,omitempty"`
		}{Nodes: nodes, Edges: edges, Topic: v.Topic})
	default:
		for _, p := range v.Pages {
			if p.Slug != r.PathValue("page_slug") {
				continue
			}
			out := spaceArticle{spacePageLink: spacePageLink{p.Slug, p.Title}, Markdown: p.Markdown, Citations: []spaceCitation{}, Links: []string{}}
			for _, l := range p.Links {
				if visible[l] {
					out.Links = append(out.Links, l)
				}
			}
			for i, e := range p.Evidence {
				out.Citations = append(out.Citations, spaceCitation{Label: "[" + strconv.Itoa(i+1) + "]", Anchor: "source-" + strconv.Itoa(i+1), Excerpt: e.Excerpt})
			}
			if n := r.PathValue("number"); n != "" {
				i, err := strconv.Atoi(n)
				if err != nil || i < 1 || i > len(out.Citations) {
					break
				}
				writeJSON(w, 200, out.Citations[i-1])
				return
			}
			writeJSON(w, 200, out)
			return
		}
		spaceErr(w, wikispaces.ErrNotFound)
	}
}
