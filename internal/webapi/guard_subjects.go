// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
)

func (s *Server) guardSubjects(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.guardAsset(w, r, rbac.PermGuardModerate)
	if !ok {
		return
	}
	kind := r.PathValue("kind")
	var result any
	var err error
	if r.Method == "GET" {
		var after int64
		if raw := r.URL.Query().Get("after"); raw != "" {
			after, err = strconv.ParseInt(raw, 10, 64)
			if err != nil || after < 0 {
				writeV1Error(w, 400, "INVALID_CURSOR", "分页位置无效", nil)
				return
			}
		}
		result, err = s.deps.ManagedGuard.Subjects(r.Context(), *chat, kind, after)
	} else {
		var in struct {
			Enabled *bool `json:"enabled"`
		}
		id, e := strconv.ParseInt(r.PathValue("user"), 10, 64)
		if e != nil || id < 1 || readJSONStrict(r, &in, 512) != nil || in.Enabled == nil {
			writeV1Error(w, 400, "INVALID_INPUT", "用户或名单操作无效", nil)
			return
		}
		err = s.deps.ManagedGuard.SetSubject(r.Context(), *chat, kind, id, *in.Enabled)
		result = map[string]bool{"enabled": *in.Enabled}
	}
	if errors.Is(err, managedguard.ErrSubjectAccess) {
		writeV1Error(w, 403, "FORBIDDEN", "需要相应范围内的管理权限", nil)
		return
	}
	if err != nil {
		s.managedGuardError(w, err)
		return
	}
	writeV1OK(w, 200, result, "")
}
