// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"errors"
	"net/http"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
)

func (s *Server) registerHostedUserBots(mux *http.ServeMux) {
	const base = "/api/v1/telegram/userbots"
	for _, pat := range []string{"GET " + base, "POST " + base, "DELETE " + base + "/{account}", "GET " + base + "/{account}/prompt", "POST " + base + "/{account}/proof", "GET " + base + "/{account}/history", "DELETE " + base + "/{account}/history/{job}", "POST /api/v1/communities/{community_id}/managed-chats/{asset_id}/userbot-history"} {
		mux.HandleFunc(pat, s.hostedUserBots)
	}
}
func (s *Server) hostedUserBots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	u, ok := UserFromContext(r.Context())
	tc, _ := tenant.FromContext(r.Context())
	if !ok || u.CSRFToken == "" || !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) {
		userBotResult(w, nil, userbotpool.ErrIdentity)
		return
	}
	p := s.deps.HostedUserBots
	id := r.PathValue("account")
	if r.Pattern == "GET /api/v1/telegram/userbots" {
		rows := []userbotpool.Account{}
		eligible := false
		if p != nil {
			var e error
			rows, e = p.List(r.Context())
			if e != nil {
				userBotResult(w, nil, e)
				return
			}
			if s.billingSvc != nil {
				e = s.billingSvc.CheckResourceEntitlement(r.Context(), "userbots", 1)
				if e != nil && !errors.Is(e, billing.ErrEntitlementExceeded) && !errors.Is(e, billing.ErrSubscriptionReadOnly) {
					userBotResult(w, nil, e)
					return
				}
				eligible = e == nil
			}
		}
		userBotResult(w, map[string]any{"enabled": p != nil, "eligible": eligible, "items": rows}, nil)
		return
	}
	if p == nil {
		writeV1Error(w, 503, "USERBOT_DISABLED", "此部署尚未启用 UserBot worker", nil)
		return
	}
	if !s.isRequestHTTPS(r) {
		writeV1Error(w, 403, "HTTPS_REQUIRED", "UserBot 授权需要 HTTPS", nil)
		return
	}
	switch r.Pattern {
	case "POST /api/v1/telegram/userbots":
		var body struct {
			Consent bool `json:"consent"`
		}
		if err := readJSONStrict(r, &body, 4096); err != nil {
			userBotResult(w, nil, userbotpool.ErrInput)
			return
		}
		key, e := p.Enroll(r.Context(), body.Consent)
		if e == nil {
			s.recordAudit(r, "userbot.enroll", key, "", true, "本人同意托管认证", 0)
		}
		userBotResult(w, map[string]string{"id": key}, e)
	case "DELETE /api/v1/telegram/userbots/{account}":
		e := p.Disable(r.Context(), id)
		if e == nil {
			s.recordAudit(r, "userbot.disable", id, "", true, "已撤销托管授权", 0)
		}
		userBotResult(w, nil, e)
	case "GET /api/v1/telegram/userbots/{account}/prompt":
		v, e := p.Prompt(r.Context(), id)
		userBotResult(w, v, e)
	case "POST /api/v1/telegram/userbots/{account}/proof":
		var proof userbotpool.Proof
		if e := readJSONStrict(r, &proof, 4096); e != nil {
			userBotResult(w, nil, userbotpool.ErrInput)
			return
		}
		userBotResult(w, nil, p.SubmitProofForSession(r.Context(), id, proof, u.sessionID))
	case "GET /api/v1/telegram/userbots/{account}/history":
		v, e := p.Jobs(r.Context(), id)
		userBotResult(w, map[string]any{"items": v}, e)
	case "DELETE /api/v1/telegram/userbots/{account}/history/{job}":
		userBotResult(w, nil, p.CancelJob(r.Context(), id, r.PathValue("job")))
	default:
		var body struct {
			Account string `json:"account_id"`
			Invite  string `json:"invite_link"`
			Days    int    `json:"days"`
			Max     int    `json:"max_messages"`
			Consent bool   `json:"consent"`
		}
		if err := readJSONStrict(r, &body, 4096); err != nil {
			userBotResult(w, nil, userbotpool.ErrInput)
			return
		}
		key, e := p.StartHistory(r.Context(), body.Account, r.PathValue("community_id"), r.PathValue("asset_id"), body.Days, body.Max, body.Consent, body.Invite)
		if e == nil {
			s.recordAudit(r, "userbot.history", body.Account, r.PathValue("asset_id"), true, "已授权私有历史回填", 0)
		}
		userBotResult(w, map[string]string{"id": key}, e)
	}
}
func userBotResult(w http.ResponseWriter, v any, e error) {
	switch {
	case e == nil:
		writeV1OK(w, 200, v, "")
	case errors.Is(e, userbotpool.ErrNotFound):
		writeV1Error(w, 404, "USERBOT_NOT_FOUND", e.Error(), nil)
	case errors.Is(e, userbotpool.ErrIdentity):
		writeV1Error(w, 403, "TELEGRAM_IDENTITY_REQUIRED", e.Error(), nil)
	case errors.Is(e, userbotpool.ErrInput):
		writeV1Error(w, 422, "USERBOT_INPUT_INVALID", e.Error(), nil)
	case errors.Is(e, userbotpool.ErrConflict):
		writeV1Error(w, 409, "USERBOT_STATE_CHANGED", e.Error(), nil)
	case errors.Is(e, billing.ErrEntitlementExceeded), errors.Is(e, billing.ErrSubscriptionReadOnly):
		writeV1Error(w, 409, "USERBOT_PLAN_LIMIT", "套餐不允许新增托管账号或任务", nil)
	default:
		writeV1Error(w, 503, "USERBOT_UNAVAILABLE", "UserBot 服务暂不可用", nil)
	}
}
