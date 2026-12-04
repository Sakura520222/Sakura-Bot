// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/lifecycle"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/runtimeconfig"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func OpenTenantLifecycle(cfg *config.Config, db *database.PlatformDB, index *privateKnowledge, cache *sharedcache.Store) (*lifecycle.Service, error) {
	objects, id, err := storage.OpenConfigured(cfg)
	if err != nil {
		return nil, err
	}
	var eraser vectorstore.TenantEraser
	vid := ""
	if index != nil {
		var ok bool
		eraser, ok = index.store.(vectorstore.TenantEraser)
		if !ok {
			return nil, lifecycle.ErrUnavailable
		}
		address := cfg.Env.Get(config.KeyQdrantURL)
		if address == "" {
			address = cfg.VectorDBPath()
		}
		hash := sha256.Sum256([]byte(address))
		vid = index.backend + "-" + hex.EncodeToString(hash[:12])
	}
	service := lifecycle.New(db, database.DialectMySQL, objects, id, eraser, vid)
	if cfg.IsSaaSMode() {
		if keys, err := runtimeconfig.KeyRing(cfg, true); err == nil {
			service.UseRetiredPaymentKeys(keys)
		}
	}
	if cache != nil {
		sharedBots := tenantLifecycleSharedBotIDs(cfg)
		service.UseTelegramCacheEraser(func(ctx context.Context, tid string, customBots []int64) error {
			return sharedcache.EraseTelegramRouting(ctx, cache.Client(), tid, sharedBots, customBots)
		})
	}
	if days := cfg.Env.Get("TENANT_FINANCIAL_RETENTION_DAYS"); days != "" {
		n, err := strconv.Atoi(days)
		if err != nil || n < 0 || n > 36500 {
			return nil, errors.New("invalid TENANT_FINANCIAL_RETENTION_DAYS")
		}
		service.FinancialRetentionDays = n
	}
	return service, nil
}

func tenantLifecycleSharedBotIDs(cfg *config.Config) []int64 {
	var botIDs []int64
	for _, token := range []string{cfg.TelegramBotToken(), cfg.QABotToken(), cfg.Env.Get("HOSTED_ASSISTANT_BOT_TOKEN")} {
		if id, ok := tg.BotIDFromToken(token); ok {
			botIDs = append(botIDs, id)
		}
	}
	return botIDs
}

func (s *Server) registerLifecycle(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/admin/tenant-lifecycle", s.handleLifecycleQueue)
	const base = "/api/v1/tenant/lifecycle"
	for _, pattern := range []string{"GET " + base, "GET " + base + "/notices", "POST " + base + "/deletion", "POST " + base + "/deletion/cancel", "POST " + base + "/exports", "POST " + base + "/exports/{id}/ticket", "GET " + base + "/exports/{id}/download"} {
		mux.HandleFunc(pattern, s.handleLifecycle)
	}
}
func (s *Server) trackTenantVectors(w http.ResponseWriter, r *http.Request) bool {
	if svc := s.deps.TenantLifecycle; svc != nil {
		if err := svc.TrackVector(r.Context()); err != nil {
			writeV1Error(w, 503, "VECTOR_LOCATION_UNAVAILABLE", "无法登记向量库归属", nil)
			return false
		}
	}
	return true
}
func (s *Server) handleLifecycleQueue(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if rbac.Authorize(s.rbacSubject(r), rbac.PermPlatformAdmin, rbac.Resource{}) != nil {
		writeV1Error(w, 403, "PLATFORM_ADMIN_REQUIRED", "需要平台所有者权限", nil)
		return
	}
	if s.deps.TenantLifecycle == nil {
		writeV1Error(w, 503, "LIFECYCLE_UNAVAILABLE", "租户生命周期服务未启用", nil)
		return
	}
	items, err := s.deps.TenantLifecycle.Queue(r.Context())
	if err != nil {
		writeV1Error(w, 503, "LIFECYCLE_UNAVAILABLE", "暂时无法读取任务状态", nil)
		return
	}
	writeV1OK(w, 200, map[string]any{"items": items}, "")
}
func (s *Server) handleLifecycle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	svc := s.deps.TenantLifecycle
	if svc == nil {
		writeV1Error(w, 503, "LIFECYCLE_UNAVAILABLE", "租户生命周期服务未启用", nil)
		return
	}
	u, ok := UserFromContext(r.Context())
	if !ok || u.CSRFToken == "" || (!s.deps.ControlPlane && (s.deps.Config == nil || !s.deps.Config.InPlaceSaaS())) {
		writeV1Error(w, 403, "OWNER_SESSION_REQUIRED", "需要平台账户会话", nil)
		return
	}
	var err error
	if r.Method == http.MethodPost && subtle.ConstantTimeCompare([]byte(u.CSRFToken), []byte(r.Header.Get("X-CSRF-Token"))) != 1 {
		writeV1Error(w, 403, "CSRF_TOKEN_REQUIRED", "请求缺少会话校验", nil)
		return
	}
	var data any
	code := 200
	switch r.Pattern {
	case "GET /api/v1/tenant/lifecycle":
		data, err = svc.State(r.Context())
	case "GET /api/v1/tenant/lifecycle/notices":
		var items []lifecycle.MemberNotice
		items, err = svc.MemberNotices(r.Context())
		data = map[string]any{"items": items}
	case "POST /api/v1/tenant/lifecycle/deletion":
		var input struct {
			Tenant string `json:"confirm_tenant"`
		}
		if readJSONStrict(r, &input, 1024) != nil {
			writeV1Error(w, 400, "INVALID_JSON", "无效确认内容", nil)
			return
		}
		err = svc.Schedule(r.Context(), input.Tenant)
		code = 202
	case "POST /api/v1/tenant/lifecycle/deletion/cancel":
		err = svc.Cancel(r.Context())
	case "POST /api/v1/tenant/lifecycle/exports":
		var id string
		id, err = svc.RequestExport(r.Context())
		data = map[string]string{"id": id}
		code = 202
	case "POST /api/v1/tenant/lifecycle/exports/{id}/ticket":
		var token string
		token, err = svc.Ticket(r.Context(), r.PathValue("id"))
		data = map[string]string{"url": "/api/v1/tenant/lifecycle/exports/" + r.PathValue("id") + "/download?ticket=" + token}
	case "GET /api/v1/tenant/lifecycle/exports/{id}/download":
		var d lifecycle.Download
		d, err = svc.DownloadForSession(r.Context(), r.PathValue("id"), r.URL.Query().Get("ticket"), u.sessionID)
		if err == nil {
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Length", strconv.FormatInt(d.Size, 10))
			w.Header().Set("Content-Disposition", `attachment; filename="sakura-tenant-export.zip"`)
			w.WriteHeader(200)
			if streamErr := d.Stream(w); streamErr != nil {
				s.logger.Warn("租户导出下载中断")
			}
			return
		}
	default:
		err = lifecycle.ErrMissing
	}
	if err == nil {
		writeV1OK(w, code, data, "")
		return
	}
	switch {
	case errors.Is(err, lifecycle.ErrDenied):
		writeV1Error(w, 403, "TENANT_OWNER_REQUIRED", "需要租户所有者及准确的确认信息", nil)
	case errors.Is(err, lifecycle.ErrState):
		writeV1Error(w, 409, "LIFECYCLE_STATE_CHANGED", "状态已变化或冷静期已结束", nil)
	case errors.Is(err, lifecycle.ErrMissing):
		writeV1Error(w, 404, "EXPORT_NOT_FOUND", "导出或下载授权不存在或已过期", nil)
	default:
		writeV1Error(w, 503, "LIFECYCLE_UNAVAILABLE", "导出或存储服务暂时不可用", nil)
	}
}
