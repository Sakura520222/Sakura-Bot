// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"crypto/subtle"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/breakglass"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"net/http"
)

func supportActor(r *http.Request, u WebUIUser, tc tenant.Context) breakglass.Actor {
	return breakglass.SessionActor(u.UserID, tc.TenantID, extractSessionCookie(r), u.IsPlatformOwner)
}
func (s *Server) registerBreakGlass(mux *http.ServeMux) {
	const admin = "/api/v1/admin/break-glass"
	const owner = "/api/v1/team/break-glass"
	type op func(http.ResponseWriter, *http.Request, *breakglass.Store, breakglass.Actor) (any, error)
	route := func(pattern string, code int, fn op) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			store := s.deps.BreakGlass
			if store == nil {
				writeV1Error(w, 503, "SUPPORT_UNAVAILABLE", "排障工单服务未启用", nil)
				return
			}
			user, ok := UserFromContext(r.Context())
			tc, err := tenant.RequireContext(r.Context())
			if !ok || err != nil || tc.ActorID != user.UserID || extractSessionCookie(r) == "" || user.CSRFToken == "" {
				writeV1Error(w, 403, "PLATFORM_SESSION_REQUIRED", "需要有效平台账户会话", nil)
				return
			}
			if r.Method != http.MethodGet && subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(user.CSRFToken)) != 1 {
				writeV1Error(w, 403, "CSRF_TOKEN_REQUIRED", "会话校验失败", nil)
				return
			}
			data, err := fn(w, r, store, supportActor(r, user, tc))
			if err == nil {
				writeV1OK(w, code, data, "")
				return
			}
			switch {
			case errors.Is(err, breakglass.ErrInvalid):
				writeV1Error(w, 400, "INVALID_SUPPORT_REQUEST", "工单请求格式无效", nil)
			case errors.Is(err, breakglass.ErrExpired):
				writeV1Error(w, 410, "SUPPORT_EXPIRED", "工单已到期", nil)
			case errors.Is(err, breakglass.ErrState):
				writeV1Error(w, 409, "SUPPORT_STATE_CHANGED", "工单状态或授权范围已变更", nil)
			case errors.Is(err, breakglass.ErrUnavailable), errors.Is(err, breakglass.ErrDenied) && r.PathValue("id") != "":
				writeV1Error(w, 404, "SUPPORT_NOT_AVAILABLE", "工单或获批资源不可用", nil)
			case errors.Is(err, breakglass.ErrDenied):
				writeV1Error(w, 403, "SUPPORT_FORBIDDEN", "此账号没有对应权限", nil)
			default:
				writeV1Error(w, 503, "SUPPORT_UNAVAILABLE", "无法完成排障授权或记录审计", nil)
			}
		})
	}
	list := func(ownerView bool) op {
		return func(_ http.ResponseWriter, r *http.Request, store *breakglass.Store, a breakglass.Actor) (any, error) {
			v, err := store.Tickets(r.Context(), a, ownerView)
			return map[string]any{"items": v}, err
		}
	}
	history := func(ownerView bool) op {
		return func(_ http.ResponseWriter, r *http.Request, store *breakglass.Store, a breakglass.Actor) (any, error) {
			return store.History(r.Context(), a, r.PathValue("id"), ownerView)
		}
	}
	route("GET "+admin+"/tickets", 200, list(false))
	route("GET "+owner+"/tickets", 200, list(true))
	route("GET "+admin+"/tickets/{id}/audit", 200, history(false))
	route("GET "+owner+"/tickets/{id}/audit", 200, history(true))
	route("POST "+admin+"/tickets", 201, func(_ http.ResponseWriter, r *http.Request, store *breakglass.Store, a breakglass.Actor) (any, error) {
		var b breakglass.Request
		if readJSONStrict(r, &b, 4096) != nil {
			return nil, breakglass.ErrInvalid
		}
		return store.Create(r.Context(), a, b)
	})
	route("POST "+owner+"/tickets/{id}/decision", 200, func(_ http.ResponseWriter, r *http.Request, store *breakglass.Store, a breakglass.Actor) (any, error) {
		var b struct {
			Decision string `json:"decision"`
			Scope    string `json:"scope_fingerprint"`
		}
		if readJSONStrict(r, &b, 1024) != nil {
			return nil, breakglass.ErrInvalid
		}
		return nil, store.Decide(r.Context(), a, r.PathValue("id"), b.Decision, b.Scope)
	})
	route("POST "+admin+"/tickets/{id}/read", 200, func(_ http.ResponseWriter, r *http.Request, store *breakglass.Store, a breakglass.Actor) (any, error) {
		var empty struct{}
		overridden := r.URL.RawQuery != "" || r.ContentLength != 0 && readJSONStrict(r, &empty, 256) != nil
		return store.Read(r.Context(), a, r.PathValue("id"), overridden)
	})
	route("GET "+admin+"/operators", 200, func(_ http.ResponseWriter, r *http.Request, store *breakglass.Store, a breakglass.Actor) (any, error) {
		v, err := store.Seats(r.Context(), a)
		return map[string]any{"items": v}, err
	})
	route("POST "+admin+"/operators", 200, func(_ http.ResponseWriter, r *http.Request, store *breakglass.Store, a breakglass.Actor) (any, error) {
		var b struct {
			Username string `json:"username"`
			Enabled  *bool  `json:"enabled"`
		}
		if readJSONStrict(r, &b, 1024) != nil || b.Enabled == nil {
			return nil, breakglass.ErrInvalid
		}
		return nil, store.Assign(r.Context(), a, b.Username, *b.Enabled)
	})
}
