// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"errors"
	"net/http"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
)

func (s *Server) handleRegistrationPolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermPlatformAdmin, rbac.Resource{}); err != nil {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "仅平台所有者可管理注册策略", nil)
		return
	}
	if s.deployMode() != deployModeSaaS || s.identitySvc == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "REGISTRATION_POLICY_UNAVAILABLE", "当前实例未启用 SaaS 注册管理", nil)
		return
	}
	var p identity.RegistrationPolicy
	var err error
	if r.Method == http.MethodPut {
		var body struct {
			Public   *bool `json:"public_enabled"`
			Revision int64 `json:"revision"`
		}
		if err := readJSONStrict(r, &body, 1024); err != nil || body.Public == nil || body.Revision < 1 {
			writeV1Error(w, http.StatusBadRequest, "INVALID_POLICY", "请指定注册策略和当前版本", nil)
			return
		}
		p, err = s.identitySvc.SetRegistrationPolicy(r.Context(), *body.Public, body.Revision)
		if err == nil {
			change := "已关闭公开注册"
			if p.Public {
				change = "已开启公开注册"
			}
			s.recordAudit(r, "platform_registration.update", "", "", true, change, 0)
		}
	} else {
		p, err = s.identitySvc.RegistrationPolicy(r.Context())
	}
	if errors.Is(err, identity.ErrRegistrationPolicyChanged) {
		writeV1Error(w, http.StatusConflict, "REGISTRATION_POLICY_CHANGED", err.Error(), nil)
		return
	}
	if err != nil {
		writeV1Error(w, http.StatusServiceUnavailable, "REGISTRATION_POLICY_UNAVAILABLE", "暂时无法读取或更新注册策略", nil)
		return
	}
	writeV1OK(w, http.StatusOK, p, "")
}
