// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/integrations"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func OpenIntegrations(cfg *config.Config, db *database.PlatformDB) *integrations.Service {
	mode := netpolicy.DeployModeSelfHosted
	if cfg.IsSaaSMode() {
		mode = netpolicy.DeployModeSaaS
	}
	return integrations.New(db, database.DialectMySQL, resolveBYOKKeyRing(cfg, mode))
}
func externalResponse(w http.ResponseWriter, data any, err error) {
	switch {
	case err == nil:
		writeV1OK(w, 200, data, "")
	case errors.Is(err, integrations.ErrInvalid):
		writeV1Error(w, 422, "INVALID_INTEGRATION", "请检查密钥权限、名称、事件和 HTTPS 地址", nil)
	case errors.Is(err, integrations.ErrCapacity):
		writeV1Error(w, 409, "INTEGRATION_LIMIT", "此租户的外部集成数量已达上限", nil)
	case errors.Is(err, integrations.ErrScope):
		writeV1Error(w, 403, "SCOPE_REQUIRED", "密钥未获此操作权限", nil)
	case errors.Is(err, integrations.ErrLimited):
		w.Header().Set("Retry-After", "60")
		writeV1Error(w, 429, "API_RATE_LIMITED", "请求过于频繁，请稍后重试", nil)
	case errors.Is(err, integrations.ErrDenied):
		writeV1Error(w, 403, "INTEGRATION_DENIED", "集成或成员授权无效", nil)
	default:
		writeV1Error(w, 503, "INTEGRATIONS_UNAVAILABLE", "外部集成服务暂不可用", nil)
	}
}

func (s *Server) registerIntegrationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+externalOpenAPIPath, serveExternalOpenAPI)
	const base = "/api/v1/communities/{community_id}/integrations"
	add := func(pattern string, fn func(http.ResponseWriter, *http.Request, string, *integrations.Service)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if s.deps.Integrations == nil {
				externalResponse(w, nil, integrations.ErrUnavailable)
				return
			}
			fn(w, r, r.PathValue("community_id"), s.deps.Integrations)
		})
	}
	add("GET "+base, func(w http.ResponseWriter, r *http.Request, cid string, svc *integrations.Service) {
		data, err := svc.Settings(r.Context(), cid)
		externalResponse(w, data, err)
	})
	add("POST "+base+"/keys", func(w http.ResponseWriter, r *http.Request, cid string, svc *integrations.Service) {
		var body struct {
			Name    string   `json:"name"`
			Scopes  []string `json:"scopes"`
			Expires int64    `json:"expires_at"`
		}
		if err := readJSONStrict(r, &body, 4096); err != nil {
			externalResponse(w, nil, integrations.ErrInvalid)
			return
		}
		key, secret, err := svc.CreateKey(r.Context(), cid, body.Name, body.Scopes, body.Expires)
		externalResponse(w, map[string]any{"key": key, "secret": secret}, err)
	})
	add("POST "+base+"/webhooks", func(w http.ResponseWriter, r *http.Request, cid string, svc *integrations.Service) {
		var body struct {
			Name     string `json:"name"`
			Endpoint string `json:"endpoint"`
			Topic    string `json:"topic"`
		}
		if err := readJSONStrict(r, &body, 4096); err != nil {
			externalResponse(w, nil, integrations.ErrInvalid)
			return
		}
		hook, secret, err := svc.CreateHook(r.Context(), cid, body.Name, body.Topic, body.Endpoint)
		externalResponse(w, map[string]any{"webhook": hook, "secret": secret}, err)
	})
	for _, resource := range []string{"keys", "webhooks"} {
		isHook := resource == "webhooks"
		add("DELETE "+base+"/"+resource+"/{id}", func(w http.ResponseWriter, r *http.Request, cid string, svc *integrations.Service) {
			externalResponse(w, nil, svc.Remove(r.Context(), cid, r.PathValue("id"), isHook))
		})
		add("POST "+base+"/"+resource+"/{id}/rotate", func(w http.ResponseWriter, r *http.Request, cid string, svc *integrations.Service) {
			secret, err := svc.Rotate(r.Context(), cid, r.PathValue("id"), isHook)
			externalResponse(w, map[string]string{"secret": secret}, err)
		})
	}
	add("POST "+base+"/deliveries/{id}/retry", func(w http.ResponseWriter, r *http.Request, cid string, svc *integrations.Service) {
		externalResponse(w, nil, svc.Retry(r.Context(), cid, r.PathValue("id")))
	})
	const external = "/api/v1/external/communities/{community_id}"
	authorized := func(pattern, scope string, fn func(http.ResponseWriter, *http.Request, integrations.KeyPrincipal)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if s.deps.Integrations == nil {
				externalResponse(w, nil, integrations.ErrUnavailable)
				return
			}
			scheme, bearer, _ := strings.Cut(r.Header.Get("Authorization"), " ")
			if !strings.EqualFold(scheme, "Bearer") {
				bearer = ""
			}
			key, err := s.deps.Integrations.Authenticate(r.Context(), bearer, r.PathValue("community_id"), scope)
			if errors.Is(err, integrations.ErrDenied) {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeV1Error(w, 401, "INVALID_API_KEY", "API 密钥、社区或授权无效", nil)
				return
			}
			if err != nil {
				externalResponse(w, nil, err)
				return
			}
			ctx := r.Context()
			key.Context.TraceID = logging.TraceID(ctx)
			if scope, ok := ctx.Value(accessScopeKey{}).(*accessScope); ok {
				scope.tenant = key.Context
			}
			ctx = tenant.WithContext(ctx, key.Context)
			ctx = logging.WithSubject(ctx, key.Context.TenantID, key.Context.CommunityID, key.Context.ActorID)
			fn(w, r.WithContext(ctx), key)
		})
	}
	authorized("GET "+external+"/managed-chats", "assets.read", func(w http.ResponseWriter, r *http.Request, k integrations.KeyPrincipal) {
		if s.tenantRepo == nil {
			externalResponse(w, nil, integrations.ErrUnavailable)
			return
		}
		items, err := s.tenantRepo.ListCommunityChats(r.Context(), k.Context.CommunityID)
		externalResponse(w, map[string]any{"items": items}, err)
	})
	authorized("GET "+external+"/workflows", "workflows.read", func(w http.ResponseWriter, r *http.Request, k integrations.KeyPrincipal) {
		if s.deps.Workflows == nil {
			externalResponse(w, nil, integrations.ErrUnavailable)
			return
		}
		items, err := s.deps.Workflows.ReadForMember(r.Context(), k.Context.CommunityID)
		workflowResult(w, items, err)
	})
	authorized("POST "+external+"/workflows/{workflow_id}/runs", "workflows.run", func(w http.ResponseWriter, r *http.Request, k integrations.KeyPrincipal) {
		if s.deps.Workflows == nil {
			externalResponse(w, nil, integrations.ErrUnavailable)
			return
		}
		var body struct {
			Asset string `json:"managed_chat_id"`
		}
		idem := r.Header.Get("Idempotency-Key")
		if !externalIdempotencyKey.MatchString(idem) || readJSONStrict(r, &body, 2048) != nil {
			externalResponse(w, nil, integrations.ErrInvalid)
			return
		}
		digest := sha256.Sum256([]byte(k.ID + "/" + idem))
		id, err := s.deps.Workflows.StartExternal(r.Context(), k.Context.CommunityID, r.PathValue("workflow_id"), body.Asset, hex.EncodeToString(digest[:20]), k.ID, k.Generation)
		workflowResult(w, map[string]string{"id": id}, err)
	})
}

var externalIdempotencyKey = regexp.MustCompile(`^[A-Za-z0-9._-]{1,96}$`)
