// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"errors"
	"net/http"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/rolegrants"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func businessRoleResult(w http.ResponseWriter, status int, data any, err error) {
	switch {
	case err == nil:
		writeV1OK(w, status, data, "")
	case errors.Is(err, rolegrants.ErrDenied):
		writeV1Error(w, 403, "BUSINESS_ROLE_DENIED", "无权管理或读取此租户授权", nil)
	case errors.Is(err, rolegrants.ErrInput):
		writeV1Error(w, 400, "BUSINESS_ROLE_INPUT", "请输入有效的角色、可授予权限与到期时间", nil)
	case errors.Is(err, rolegrants.ErrMissing):
		writeV1Error(w, 404, "BUSINESS_ROLE_MISSING", "未在当前租户找到该成员、社区或有效角色", nil)
	case errors.Is(err, rolegrants.ErrConflict):
		writeV1Error(w, 409, "BUSINESS_ROLE_CHANGED", "角色或授权已变更，请刷新后再试", nil)
	default:
		writeV1Error(w, 503, "BUSINESS_ROLE_UNAVAILABLE", "暂时无法读取或保存业务授权", nil)
	}
}
func (s *Server) registerBusinessRoles(mux *http.ServeMux) {
	const base = "/api/v1/team/business-roles"
	add := func(pattern string, fn func(http.ResponseWriter, *http.Request, *rolegrants.Store)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			u, ok := UserFromContext(r.Context())
			tc, e := tenant.RequireContext(r.Context())
			if !ok || e != nil || u.CSRFToken == "" || u.UserID != tc.ActorID {
				businessRoleResult(w, 0, nil, rolegrants.ErrDenied)
				return
			}
			if s.deps.BusinessRoles == nil {
				businessRoleResult(w, 0, nil, errors.New("unavailable"))
				return
			}
			fn(w, r, s.deps.BusinessRoles)
		})
	}
	body := func(w http.ResponseWriter, r *http.Request, in any) bool {
		if readJSONStrict(r, in, 8192) != nil {
			businessRoleResult(w, 0, nil, rolegrants.ErrInput)
			return false
		}
		return true
	}
	add("GET "+base, func(w http.ResponseWriter, r *http.Request, s *rolegrants.Store) {
		data, e := s.Overview(r.Context())
		businessRoleResult(w, 200, data, e)
	})
	save := func(w http.ResponseWriter, r *http.Request, s *rolegrants.Store) {
		var in rolegrants.Definition
		if !body(w, r, &in) {
			return
		}
		v, e := s.Save(r.Context(), r.PathValue("role"), in)
		status := 200
		if r.Method == "POST" {
			status = 201
		}
		businessRoleResult(w, status, v, e)
	}
	add("POST "+base, save)
	add("PUT "+base+"/{role}", save)
	add("DELETE "+base+"/{role}", func(w http.ResponseWriter, r *http.Request, s *rolegrants.Store) {
		var in struct {
			Version int64 `json:"version"`
		}
		if body(w, r, &in) {
			businessRoleResult(w, 200, true, s.Disable(r.Context(), r.PathValue("role"), in.Version))
		}
	})
	add("POST /api/v1/team/business-grants", func(w http.ResponseWriter, r *http.Request, s *rolegrants.Store) {
		var in rolegrants.Assignment
		if body(w, r, &in) {
			v, e := s.Assign(r.Context(), in)
			businessRoleResult(w, 200, v, e)
		}
	})
	add("DELETE /api/v1/team/business-grants/{grant}", func(w http.ResponseWriter, r *http.Request, s *rolegrants.Store) {
		var in struct {
			Version int64 `json:"version"`
		}
		if body(w, r, &in) {
			businessRoleResult(w, 200, true, s.Revoke(r.Context(), r.PathValue("grant"), in.Version))
		}
	})
	add("GET /api/v1/communities/{community_id}/business-permissions", func(w http.ResponseWriter, r *http.Request, s *rolegrants.Store) {
		v, e := s.Effective(r.Context(), r.PathValue("community_id"))
		businessRoleResult(w, 200, v, e)
	})
}
