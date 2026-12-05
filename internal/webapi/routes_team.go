// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"crypto/subtle"
	"errors"
	"net/http"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func (s *Server) registerTeamRoutes(mux *http.ServeMux) {
	type operation func(http.ResponseWriter, *http.Request, tenant.Context)
	add := func(pattern string, op operation) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			u, ok := UserFromContext(r.Context())
			tc, err := tenant.RequireContext(r.Context())
			if !ok || err != nil || u.CSRFToken == "" || s.identitySvc == nil {
				writeV1Error(w, http.StatusForbidden, "PLATFORM_ACCOUNT_REQUIRED", "团队操作需要已登录的平台账号", nil)
				return
			}
			op(w, r, tc)
		})
	}
	add("GET /api/v1/team/me", s.handleTeamMe)
	add("POST /api/v1/team/switch", s.handleTeamSwitch)
	add("GET /api/v1/team", func(w http.ResponseWriter, r *http.Request, _ tenant.Context) {
		result, err := s.identitySvc.TeamOverview(r.Context())
		teamResult(w, result, err)
	})
	add("POST /api/v1/team/invites", func(w http.ResponseWriter, r *http.Request, _ tenant.Context) {
		var input struct {
			Username string `json:"username"`
			identity.TeamAssignment
		}
		if !teamBody(w, r, &input) {
			return
		}
		id, err := s.identitySvc.InviteTeammate(r.Context(), input.Username, input.TeamAssignment)
		teamResult(w, map[string]string{"id": id}, err)
	})
	add("POST /api/v1/team/invites/{invite_id}/respond", func(w http.ResponseWriter, r *http.Request, tc tenant.Context) {
		var input struct {
			Accept *bool `json:"accept"`
		}
		if !teamBody(w, r, &input) {
			return
		}
		if input.Accept == nil {
			teamResult(w, nil, identity.ErrTeamInput)
			return
		}
		err := s.identitySvc.RespondTeamInvite(r.Context(), tc.ActorID, r.PathValue("invite_id"), *input.Accept, s.teamAdmission())
		teamResult(w, nil, err)
	})
	add("DELETE /api/v1/team/invites/{invite_id}", func(w http.ResponseWriter, r *http.Request, _ tenant.Context) {
		teamResult(w, nil, s.identitySvc.CancelTeamInvite(r.Context(), r.PathValue("invite_id")))
	})
	add("PUT /api/v1/team/members/{user_id}", func(w http.ResponseWriter, r *http.Request, _ tenant.Context) {
		var input identity.TeamAssignment
		if !teamBody(w, r, &input) {
			return
		}
		teamResult(w, nil, s.identitySvc.ChangeTeamMember(r.Context(), r.PathValue("user_id"), &input, false))
	})
	add("DELETE /api/v1/team/members/{user_id}", func(w http.ResponseWriter, r *http.Request, _ tenant.Context) {
		teamResult(w, nil, s.identitySvc.ChangeTeamMember(r.Context(), r.PathValue("user_id"), nil, false))
	})
	add("POST /api/v1/team/transfer", func(w http.ResponseWriter, r *http.Request, _ tenant.Context) {
		var input struct {
			UserID    string `json:"user_id"`
			Confirmed bool   `json:"confirmed"`
		}
		if !teamBody(w, r, &input) {
			return
		}
		if !input.Confirmed || input.UserID == "" {
			teamResult(w, nil, identity.ErrTeamInput)
			return
		}
		teamResult(w, nil, s.identitySvc.ChangeTeamMember(r.Context(), input.UserID, nil, true))
	})
	save := func(w http.ResponseWriter, r *http.Request, _ tenant.Context) {
		var input identity.CommunityEdit
		if !teamBody(w, r, &input) {
			return
		}
		id, err := s.identitySvc.SaveCommunity(r.Context(), r.PathValue("community_id"), input, s.teamAdmission())
		teamResult(w, map[string]string{"id": id}, err)
	}
	add("POST /api/v1/communities", save)
	add("PUT /api/v1/communities/{community_id}", save)
}

func (s *Server) teamAdmission() identity.ResourceAdmission {
	if s.deployMode() != deployModeSaaS {
		return nil
	}
	// AdmitTeamResource fails closed if the hosted billing service is unavailable.
	return s.billingSvc.AdmitTeamResource
}

func (s *Server) handleTeamMe(w http.ResponseWriter, r *http.Request, tc tenant.Context) {
	items, err := s.identitySvc.Memberships(r.Context(), tc.ActorID)
	if err != nil {
		teamResult(w, nil, err)
		return
	}
	invites, err := s.identitySvc.TeamInvites(r.Context(), tc.ActorID, "")
	teamResult(w, map[string]any{"memberships": items, "invitations": invites}, err)
}

func (s *Server) handleTeamSwitch(w http.ResponseWriter, r *http.Request, _ tenant.Context) {
	if expected := r.Header.Get("X-CSRF-Token"); expected != "" {
		user, _ := UserFromContext(r.Context())
		if subtle.ConstantTimeCompare([]byte(user.CSRFToken), []byte(expected)) != 1 {
			writeV1Error(w, http.StatusForbidden, "CSRF_SESSION_CHANGED", "登录会话已改变，请刷新页面", nil)
			return
		}
	}
	var input struct {
		TenantID string `json:"tenant_id"`
	}
	if !teamBody(w, r, &input) {
		return
	}
	sess, err := s.identitySvc.SwitchTenant(r.Context(), extractSessionCookie(r), input.TenantID, s.realClientIP(r), r.UserAgent())
	if err != nil {
		teamResult(w, nil, err)
		return
	}
	s.setSessionCookie(w, r, sess.AccessToken, int(identity.AccessTokenTTL.Seconds()))
	s.setRefreshCookie(w, r, sess.RefreshToken, int(identity.RefreshTokenTTL.Seconds()))
	teamResult(w, map[string]string{"tenant_id": sess.Principal.TenantID}, nil)
}

func teamBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := readJSONStrict(r, dst, 16<<10); err != nil {
		teamResult(w, nil, identity.ErrTeamInput)
		return false
	}
	return true
}

func teamResult(w http.ResponseWriter, data any, err error) {
	switch {
	case err == nil:
		writeV1OK(w, http.StatusOK, data, "")
	case errors.Is(err, identity.ErrTeamInput):
		writeV1Error(w, http.StatusUnprocessableEntity, "INVALID_TEAM_INPUT", err.Error(), nil)
	case errors.Is(err, identity.ErrTeamDenied):
		writeV1Error(w, http.StatusForbidden, "TEAM_FORBIDDEN", err.Error(), nil)
	case errors.Is(err, identity.ErrTeamNotFound):
		writeV1Error(w, http.StatusNotFound, "TEAM_RESOURCE_NOT_FOUND", err.Error(), nil)
	case errors.Is(err, identity.ErrTeamConflict):
		writeV1Error(w, http.StatusConflict, "TEAM_STATE_CHANGED", err.Error(), nil)
	case errors.Is(err, billing.ErrEntitlementExceeded), errors.Is(err, billing.ErrSubscriptionReadOnly):
		writeV1Error(w, http.StatusConflict, "PLAN_LIMIT_REACHED", err.Error(), nil)
	case errors.Is(err, identity.ErrSessionInvalid):
		writeV1Error(w, http.StatusUnauthorized, "SESSION_INVALID", "请重新登录", nil)
	default:
		writeV1Error(w, http.StatusInternalServerError, "TEAM_UNAVAILABLE", "暂时无法完成团队操作", nil)
	}
}
