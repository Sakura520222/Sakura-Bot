// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"errors"
	"net/http"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
)

func spaceErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, wikispaces.ErrForbidden):
		writeV1Error(w, 403, "WIKI_FORBIDDEN", "需要当前社区的相应 Wiki 权限", nil)
	case errors.Is(err, wikispaces.ErrNotFound):
		writeV1Error(w, 404, "WIKI_NOT_FOUND", "Wiki 空间或内容不存在", nil)
	case errors.Is(err, wikispaces.ErrInput):
		writeV1Error(w, 400, "WIKI_INPUT", "Wiki 输入无效", nil)
	case errors.Is(err, wikispaces.ErrConflict), errors.Is(err, wikispaces.ErrEvidence):
		writeV1Error(w, 409, "WIKI_CHANGED", "空间、版本或来源已变更，请刷新核对", nil)
	case errors.Is(err, billing.ErrEntitlementExceeded), errors.Is(err, billing.ErrSubscriptionReadOnly):
		writeV1Error(w, 403, "WIKI_ENTITLEMENT", "当前套餐的 Wiki 权益不足", nil)
	default:
		writeV1Error(w, 503, "WIKI_UNAVAILABLE", "Wiki 服务暂时不可用", nil)
	}
}
func spaceBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := readJSONStrict(r, v, 192<<10); err != nil {
		spaceErr(w, wikispaces.ErrInput)
		return false
	}
	return true
}
func spaceResult(w http.ResponseWriter, status int, value any, err error) {
	if err != nil {
		spaceErr(w, err)
		return
	}
	writeV1OK(w, status, value, "")
}

const spaceBase = "/api/v1/communities/{community_id}/wiki-spaces"

func (s *Server) registerWikiSpaceRoutes(mux *http.ServeMux) {
	add := func(method, suffix string, op func(http.ResponseWriter, *http.Request, *wikispaces.Store, string, string)) {
		mux.HandleFunc(method+" "+spaceBase+suffix, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			u, ok := UserFromContext(r.Context())
			tc, err := tenant.RequireContext(r.Context())
			if !ok || err != nil || u.CSRFToken == "" || tc.ActorID != u.UserID {
				spaceErr(w, wikispaces.ErrForbidden)
				return
			}
			if s.deps.WikiSpaces == nil {
				spaceErr(w, errors.New("unavailable"))
				return
			}
			op(w, r, s.deps.WikiSpaces, r.PathValue("community_id"), r.PathValue("space"))
		})
	}
	add("GET", "", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, _ string) {
		v, e := db.List(r.Context(), cid)
		spaceResult(w, 200, v, e)
	})
	add("POST", "", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, _ string) {
		var in struct {
			Slug string `json:"slug"`
			Name string `json:"name"`
		}
		if !spaceBody(w, r, &in) {
			return
		}
		v, e := db.Create(r.Context(), cid, in.Slug, in.Name)
		spaceResult(w, 201, v, e)
	})
	entity := "/{space}"
	add("GET", entity, func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		v, e := db.Get(r.Context(), cid, id)
		spaceResult(w, 200, v, e)
	})
	add("PUT", entity, func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		var in struct {
			Name    string `json:"name"`
			Enabled *bool  `json:"enabled"`
			Version int64  `json:"version"`
		}
		if !spaceBody(w, r, &in) {
			return
		}
		if in.Enabled == nil {
			spaceErr(w, wikispaces.ErrInput)
			return
		}
		v, e := db.Update(r.Context(), cid, id, in.Version, in.Name, *in.Enabled)
		spaceResult(w, 200, v, e)
	})
	add("DELETE", entity, func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		var in struct {
			Version int64 `json:"version"`
		}
		if !spaceBody(w, r, &in) {
			return
		}
		spaceResult(w, 200, true, db.Delete(r.Context(), cid, id, in.Version))
	})
	add("GET", entity+"/grants", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		v, e := db.Grants(r.Context(), cid, id)
		spaceResult(w, 200, v, e)
	})
	add("PUT", entity+"/grants/{asset}", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		var in struct {
			Version int64 `json:"version"`
			Enabled *bool `json:"enabled"`
			Public  bool  `json:"public"`
		}
		if !spaceBody(w, r, &in) {
			return
		}
		if in.Enabled == nil {
			spaceErr(w, wikispaces.ErrInput)
			return
		}
		v, e := db.SetSourcePolicy(r.Context(), cid, id, r.PathValue("asset"), in.Version, *in.Enabled, in.Public)
		spaceResult(w, 200, v, e)
	})
	add("GET", entity+"/readers", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		v, e := db.Readers(r.Context(), cid, id)
		spaceResult(w, 200, v, e)
	})
	add("PUT", entity+"/readers/{user}", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		var in struct {
			Enabled *bool `json:"enabled"`
		}
		if !spaceBody(w, r, &in) {
			return
		}
		if in.Enabled == nil {
			spaceErr(w, wikispaces.ErrInput)
			return
		}
		spaceResult(w, 200, true, db.SetReader(r.Context(), cid, id, r.PathValue("user"), *in.Enabled))
	})
	add("GET", entity+"/sources/{asset}", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		v, e := db.Sources(r.Context(), cid, id, r.PathValue("asset"), 64)
		spaceResult(w, 200, v, e)
	})
	add("GET", entity+"/revisions", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		v, e := db.Revisions(r.Context(), cid, id)
		spaceResult(w, 200, v, e)
	})
	add("POST", entity+"/revisions", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		var in wikispaces.DraftInput
		if !spaceBody(w, r, &in) {
			return
		}
		v, e := db.Draft(r.Context(), cid, id, in)
		spaceResult(w, 201, v, e)
	})
	add("POST", entity+"/revisions/{revision}/review", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		var in struct {
			Approve *bool `json:"approve"`
		}
		if !spaceBody(w, r, &in) {
			return
		}
		if in.Approve == nil {
			spaceErr(w, wikispaces.ErrInput)
			return
		}
		spaceResult(w, 200, true, db.Review(r.Context(), cid, id, r.PathValue("revision"), *in.Approve))
	})
	add("GET", entity+"/publications", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		v, e := db.History(r.Context(), cid, id)
		spaceResult(w, 200, v, e)
	})
	add("POST", entity+"/publications", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		var in struct {
			Version   int64    `json:"version"`
			Revisions []string `json:"revisions"`
		}
		if !spaceBody(w, r, &in) {
			return
		}
		v, e := db.Publish(r.Context(), cid, id, in.Version, in.Revisions)
		spaceResult(w, 201, v, e)
	})
	add("POST", entity+"/publications/{publication}/rollback", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		var in struct {
			Version int64 `json:"version"`
		}
		if !spaceBody(w, r, &in) {
			return
		}
		v, e := db.Rollback(r.Context(), cid, id, r.PathValue("publication"), in.Version)
		spaceResult(w, 200, v, e)
	})
	add("POST", entity+"/withdraw", func(w http.ResponseWriter, r *http.Request, db *wikispaces.Store, cid, id string) {
		var in struct {
			Version int64 `json:"version"`
		}
		if !spaceBody(w, r, &in) {
			return
		}
		spaceResult(w, 200, true, db.Withdraw(r.Context(), cid, id, in.Version))
	})
	s.registerSpaceBuildRoutes(mux)
	s.registerSpaceReader(mux)
	s.registerWikiDomainRoutes(mux)
}
