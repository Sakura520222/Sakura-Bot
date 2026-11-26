// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"errors"
	"net/http"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikibuild"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
)

func (s *Server) registerSpaceBuildRoutes(mux *http.ServeMux) {
	base := spaceBase + "/{space}/builds"
	for _, op := range []string{"GET " + base, "POST " + base, "GET " + base + "/quotes"} {
		mux.HandleFunc(op, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			tc, e := tenant.RequireContext(r.Context())
			u, ok := UserFromContext(r.Context())
			if !ok || e != nil || u.CSRFToken == "" || tc.ActorID != u.UserID || !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) {
				spaceErr(w, wikispaces.ErrForbidden)
				return
			}
			b := s.deps.WikiBuilds
			if b == nil {
				writeV1Error(w, 503, "WIKI_BUILD_UNAVAILABLE", "Wiki 构建服务暂不可用", nil)
				return
			}
			cid, id := r.PathValue("community_id"), r.PathValue("space")
			status := 200
			var value any
			var err error
			switch op {
			case "POST " + base:
				var in wikibuild.Input
				if !spaceBody(w, r, &in) {
					return
				}
				value, err = b.Enqueue(r.Context(), cid, id, r.Header.Get("Idempotency-Key"), in)
				status = 202
			case "GET " + base + "/quotes":
				value, err = b.Quotes(r.Context(), cid, id)
			default:
				value, err = b.List(r.Context(), cid, id)
			}
			switch {
			case err == nil:
				writeV1OK(w, status, value, "")
			case errors.Is(err, wikibuild.ErrInvalid):
				spaceErr(w, wikispaces.ErrInput)
			case errors.Is(err, wikibuild.ErrForbidden):
				spaceErr(w, wikispaces.ErrForbidden)
			case errors.Is(err, wikibuild.ErrConflict), errors.Is(err, wikibuild.ErrEvidence):
				spaceErr(w, wikispaces.ErrConflict)
			default:
				s.tenantAIError(w, err)
			}
		})
	}
}
