// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"errors"
	"net/http"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
)

func (s *Server) registerCustomBotRoutes(mux *http.ServeMux) {
	const base = "/api/v1/telegram/custom-bots"
	for _, pattern := range []string{"GET " + base, "POST " + base, "PUT " + base + "/{bot_account}", "DELETE " + base + "/{bot_account}"} {
		mux.HandleFunc(pattern, s.handleCustomBots)
	}
}

func (s *Server) handleCustomBots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u, ok := UserFromContext(r.Context())
	tc, _ := tenant.FromContext(r.Context())
	if !ok || u.CSRFToken == "" || !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) {
		customBotError(w, botingress.ErrCustomDenied)
		return
	}
	m := s.deps.CustomBots
	if r.Method == http.MethodGet {
		items := []botingress.CustomAccount{}
		eligible := false
		if m != nil {
			var err error
			items, err = m.List(r.Context(), false)
			if err != nil {
				customBotError(w, err)
				return
			}
			if s.billingSvc != nil {
				err = s.billingSvc.CheckResourceEntitlement(r.Context(), "custom_bot", 1)
				if err != nil && !errors.Is(err, billing.ErrSubscriptionReadOnly) && !errors.Is(err, billing.ErrEntitlementExceeded) {
					customBotError(w, err)
					return
				}
				eligible = err == nil
			}
		}
		writeV1OK(w, http.StatusOK, map[string]any{"enabled": m != nil, "eligible": eligible, "items": items}, "")
		return
	}
	if m == nil {
		customBotError(w, botingress.ErrCustomUnavailable)
		return
	}
	if !s.isRequestHTTPS(r) {
		writeV1Error(w, http.StatusForbidden, "HTTPS_REQUIRED", "配置 Bot Token 需要 HTTPS", nil)
		return
	}
	var input struct {
		Token      string `json:"token"`
		Generation int64  `json:"generation"`
	}
	if err := readJSONStrict(r, &input, 2048); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_INPUT", "Bot 账号请求无效", nil)
		return
	}
	id := r.PathValue("bot_account")
	if r.Method == http.MethodDelete {
		if err := m.Disable(r.Context(), id, input.Generation); err != nil {
			customBotError(w, err)
			return
		}
		s.recordAudit(r, "custom_bot.disable", id, "", true, "已停用租户 Bot", 0)
		writeV1OK(w, http.StatusAccepted, map[string]string{"id": id}, "")
		return
	}
	account, err := m.Configure(r.Context(), id, input.Token, input.Generation)
	if err != nil {
		customBotError(w, err)
		return
	}
	s.recordAudit(r, "custom_bot.configure", account.ID, "", true, "已登记租户 Bot", 0)
	writeV1OK(w, http.StatusAccepted, account, "")
}

func customBotError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, billing.ErrEntitlementExceeded), errors.Is(err, billing.ErrSubscriptionReadOnly):
		writeV1Error(w, http.StatusForbidden, "CUSTOM_BOT_PLAN_REQUIRED", "当前套餐未启用自有 Bot", nil)
	case errors.Is(err, botingress.ErrCustomDenied):
		writeV1Error(w, http.StatusForbidden, "CUSTOM_BOT_DENIED", err.Error(), nil)
	case errors.Is(err, botingress.ErrCustomInactive):
		writeV1Error(w, http.StatusNotFound, "CUSTOM_BOT_INACTIVE", err.Error(), nil)
	case errors.Is(err, botingress.ErrCustomConflict):
		writeV1Error(w, http.StatusConflict, "CUSTOM_BOT_CONFLICT", err.Error(), nil)
	case errors.Is(err, botingress.ErrCustomToken):
		writeV1Error(w, http.StatusUnprocessableEntity, "INVALID_BOT_TOKEN", err.Error(), nil)
	default:
		writeV1Error(w, http.StatusServiceUnavailable, "CUSTOM_BOT_UNAVAILABLE", "自有 Bot 服务暂时不可用", nil)
	}
}
