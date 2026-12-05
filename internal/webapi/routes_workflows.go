// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"errors"
	"net/http"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func (s *Server) registerWorkflowRoutes(mux *http.ServeMux) {
	const prefix = "/api/v1/communities/{community_id}/workflows"
	add := func(pattern string, op func(http.ResponseWriter, *http.Request, string)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			cid := r.PathValue("community_id")
			tc, err := tenant.RequireContext(r.Context())
			if err != nil || s.rbacSubject(r).UserID == "" {
				workflowResult(w, nil, automation.ErrDenied)
				return
			}
			if err := rbac.Authorize(s.rbacSubject(r), rbac.PermContentOperate, rbac.Resource{TenantID: tc.TenantID, CommunityID: cid}); err != nil {
				workflowResult(w, nil, automation.ErrDenied)
				return
			}
			if s.deps.Workflows == nil {
				writeV1Error(w, 503, "WORKFLOWS_UNAVAILABLE", "工作流服务未就绪", nil)
				return
			}
			op(w, r, cid)
		})
	}
	add("GET "+prefix, func(w http.ResponseWriter, r *http.Request, cid string) {
		// Explicitly check current membership before returning activity for this community.
		o, err := s.deps.Workflows.ReadForMember(r.Context(), cid)
		workflowResult(w, o, err)
	})
	add("GET "+prefix+"/blocking", func(w http.ResponseWriter, r *http.Request, cid string) {
		page, err := s.deps.Workflows.BlockingHeadsForMember(r.Context(), cid, r.URL.Query().Get("after"))
		workflowResult(w, page, err)
	})
	save := func(w http.ResponseWriter, r *http.Request, cid string) {
		var body struct {
			Version    int                   `json:"version"`
			Enabled    bool                  `json:"enabled"`
			Definition automation.Definition `json:"definition"`
		}
		if !workflowBody(w, r, &body) {
			return
		}
		rule, err := s.deps.Workflows.Save(r.Context(), cid, r.PathValue("workflow_id"), body.Version, body.Enabled, body.Definition)
		workflowResult(w, rule, err)
	}
	add("POST "+prefix, save)
	add("PUT "+prefix+"/{workflow_id}", save)
	add("DELETE "+prefix+"/{workflow_id}", func(w http.ResponseWriter, r *http.Request, cid string) {
		var body struct {
			Version int `json:"version"`
		}
		if !workflowBody(w, r, &body) {
			return
		}
		workflowResult(w, nil, s.deps.Workflows.Remove(r.Context(), cid, r.PathValue("workflow_id"), body.Version))
	})
	add("POST "+prefix+"/preview", func(w http.ResponseWriter, r *http.Request, _ string) {
		var body struct {
			Definition automation.Definition `json:"definition"`
			Sample     string                `json:"sample"`
		}
		if !workflowBody(w, r, &body) {
			return
		}
		if err := body.Definition.Validate(); err != nil {
			workflowResult(w, nil, err)
			return
		}
		branch, steps := body.Definition.DryRun(body.Sample)
		workflowResult(w, map[string]any{"branch": branch, "steps": steps}, nil)
	})
	add("POST "+prefix+"/{workflow_id}/runs", func(w http.ResponseWriter, r *http.Request, cid string) {
		var body struct {
			Asset string `json:"managed_chat_id"`
		}
		if !workflowBody(w, r, &body) {
			return
		}
		id, err := s.deps.Workflows.Start(r.Context(), cid, r.PathValue("workflow_id"), body.Asset, r.Header.Get("Idempotency-Key"))
		workflowResult(w, map[string]string{"id": id}, err)
	})
	add("POST "+prefix+"/runs/{run_id}/decision", func(w http.ResponseWriter, r *http.Request, cid string) {
		scope, _ := tenant.FromContext(r.Context())
		if err := rbac.Authorize(s.rbacSubject(r), rbac.PermCommunityManage, rbac.Resource{TenantID: scope.TenantID, CommunityID: cid}); err != nil {
			workflowResult(w, nil, automation.ErrDenied)
			return
		}
		var body struct {
			Decision     string `json:"decision"`
			ExpectedStep *int   `json:"expected_step"`
		}
		if !workflowBody(w, r, &body) {
			return
		}
		workflowResult(w, nil, s.deps.Workflows.Decide(r.Context(), cid, r.PathValue("run_id"), body.Decision, body.ExpectedStep))
	})
}

func workflowBody(w http.ResponseWriter, r *http.Request, out any) bool {
	if err := readJSONStrict(r, out, 32*1024); err != nil {
		writeV1Error(w, 400, "INVALID_JSON", "无效的工作流请求", nil)
		return false
	}
	return true
}
func workflowResult(w http.ResponseWriter, data any, err error) {
	switch {
	case err == nil:
		writeV1OK(w, 200, data, "")
	case errors.Is(err, automation.ErrInvalid):
		writeV1Error(w, 422, "INVALID_WORKFLOW", err.Error(), nil)
	case errors.Is(err, automation.ErrConflict):
		writeV1Error(w, 409, "WORKFLOW_CHANGED", err.Error(), nil)
	case errors.Is(err, automation.ErrMissing):
		writeV1Error(w, 404, "WORKFLOW_NOT_FOUND", err.Error(), nil)
	case errors.Is(err, automation.ErrDenied):
		writeV1Error(w, 403, "WORKFLOW_DENIED", err.Error(), nil)
	case errors.Is(err, billing.ErrEntitlementExceeded), errors.Is(err, billing.ErrSubscriptionReadOnly):
		writeV1Error(w, 409, "WORKFLOW_LIMIT", err.Error(), nil)
	default:
		writeV1Error(w, 503, "WORKFLOW_UNAVAILABLE", "暂时无法处理工作流", nil)
	}
}
