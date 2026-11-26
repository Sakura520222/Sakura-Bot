// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rolegrants"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func (s *Server) registerMedia(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/admin/media/migration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if err := rbac.Authorize(s.rbacSubject(r), rbac.PermPlatformOps, rbac.Resource{}); err != nil {
			writeV1Error(w, http.StatusForbidden, "FORBIDDEN", "需要平台运维权限", nil)
			return
		}
		if s.deps.WikiMediaStatus == nil {
			mediaError(w, mediaassets.ErrUnavailable)
			return
		}
		result, err := s.deps.WikiMediaStatus(r.Context())
		if err != nil {
			mediaError(w, err)
			return
		}
		writeV1OK(w, http.StatusOK, result, "")
	})
	const base = "/api/v1/communities/{community_id}/media"
	mux.HandleFunc("GET "+base, s.communityMedia)
	mux.HandleFunc("PUT "+base+"/{media_id}", s.communityMedia)
	mux.HandleFunc("GET "+base+"/{media_id}", s.communityMedia)
	mux.HandleFunc("DELETE "+base+"/{media_id}", s.communityMedia)
}
func (s *Server) communityMedia(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	cid, id := r.PathValue("community_id"), r.PathValue("media_id")
	tc, _ := tenant.FromContext(r.Context())
	perm := rbac.PermAnalyticsRead
	if r.Method == http.MethodPut || r.Method == http.MethodDelete {
		perm = rbac.PermContentOperate
	}
	var delegated string
	authority := func(permission string) bool {
		u, ok := UserFromContext(r.Context())
		if s.deps.BusinessRoles == nil || !ok || u.CSRFToken == "" || u.UserID != tc.ActorID {
			return false
		}
		allowed, err := s.deps.BusinessRoles.Allowed(r.Context(), cid, permission)
		return err == nil && allowed
	}
	forbidden := func() { writeV1Error(w, 403, "MEDIA_FORBIDDEN", "无权访问此社区媒体", nil) }
	if err := rbac.Authorize(s.rbacSubject(r), perm, rbac.Resource{TenantID: tc.TenantID, CommunityID: cid}); err != nil {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			delegated = rolegrants.MediaRead
		case http.MethodPut:
			delegated = rolegrants.MediaUpload
		default:
			forbidden()
			return
		}
		if !authority(delegated) {
			forbidden()
			return
		}
	}
	assets := s.deps.MediaAssets
	if assets == nil {
		mediaError(w, mediaassets.ErrUnavailable)
		return
	}
	// ObjectStorage verifies the checksum of a bounded in-memory payload. Limit simultaneous
	// buffers so a burst of multi-MiB uploads does not exhaust a small self-hosted process.
	if id != "" && r.Method != http.MethodDelete {
		select {
		case s.mediaIO <- struct{}{}:
			defer func() { <-s.mediaIO }()
		default:
			w.Header().Set("Retry-After", "1")
			writeV1Error(w, http.StatusTooManyRequests, "MEDIA_BUSY", "媒体传输繁忙，请稍后重试", nil)
			return
		}
	}
	switch r.Method {
	case http.MethodPut:
		r.Body = http.MaxBytesReader(w, r.Body, mediaassets.MaxUploadBytes)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			var max *http.MaxBytesError
			if errors.As(err, &max) {
				writeV1Error(w, http.StatusRequestEntityTooLarge, "MEDIA_TOO_LARGE", "单个媒体文件上限为 8 MiB", nil)
			} else {
				mediaError(w, mediaassets.ErrInvalid)
			}
			return
		}
		var admission func(*sql.Tx) error
		if delegated != "" {
			admission = func(tx *sql.Tx) error {
				ok, err := s.deps.BusinessRoles.InSQLTx(r.Context(), tx, cid, delegated)
				if err != nil {
					return err
				}
				if !ok {
					return rolegrants.ErrDenied
				}
				return nil
			}
		}
		a, err := assets.UploadWithAuthorization(r.Context(), cid, id, r.URL.Query().Get("name"), data, admission)
		if errors.Is(err, rolegrants.ErrDenied) {
			forbidden()
			return
		}
		if err != nil {
			mediaError(w, err)
			return
		}
		writeV1OK(w, http.StatusOK, a, "")
	case http.MethodDelete:
		if err := assets.Remove(r.Context(), cid, id); err != nil {
			mediaError(w, err)
			return
		}
		writeV1OK(w, http.StatusOK, nil, "")
	default:
		if id == "" {
			items, err := assets.List(r.Context(), cid, r.URL.Query().Get("after"))
			if err != nil {
				mediaError(w, err)
				return
			}
			if delegated != "" && !authority(delegated) {
				forbidden()
				return
			}
			next := ""
			if len(items) > 50 {
				items = items[:50]
				next = items[49].ID
			}
			writeV1OK(w, http.StatusOK, map[string]any{"items": items, "next": next}, "")
			return
		}
		a, data, err := assets.Download(r.Context(), cid, id)
		if err != nil {
			mediaError(w, err)
			return
		}
		if delegated != "" && !authority(delegated) {
			forbidden()
			return
		}
		w.Header().Set("Content-Type", a.ContentType)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": a.Name}))
		w.Header().Set("ETag", `"`+a.Digest+`"`)
		http.ServeContent(w, r, a.Name, time.UnixMilli(a.CreatedMS), bytes.NewReader(data))
	}
}
func mediaError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, mediaassets.ErrNotFound):
		writeV1Error(w, http.StatusNotFound, "MEDIA_NOT_FOUND", "媒体不存在", nil)
	case errors.Is(err, mediaassets.ErrInvalid):
		writeV1Error(w, http.StatusUnprocessableEntity, "INVALID_MEDIA", "文件名、文件类型或内容无效", nil)
	case errors.Is(err, mediaassets.ErrConflict):
		writeV1Error(w, http.StatusConflict, "MEDIA_CONFLICT", "文件标识已用于其他内容", nil)
	case errors.Is(err, billing.ErrEntitlementExceeded), errors.Is(err, billing.ErrSubscriptionReadOnly):
		writeV1Error(w, http.StatusConflict, "STORAGE_LIMIT", "套餐存储额度不足", nil)
	default:
		writeV1Error(w, http.StatusServiceUnavailable, "MEDIA_UNAVAILABLE", "媒体存储暂时不可用", nil)
	}
}
