package webapi

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var completionKey = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,112}$`)

func (s *Server) registerV1AIRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/ai/completions", s.handleV1Complete)
	mux.HandleFunc("POST "+publicAISearchPath, s.handleV1PublicAISearch)
	mux.HandleFunc("GET /api/v1/ai/platform-model", s.handleV1PlatformModel)
	mux.HandleFunc("POST /api/v1/admin/model-prices", s.handleV1PublishPrice)
	mux.HandleFunc("GET /api/v1/admin/model-prices", s.handleV1PublishedPrices)
	mux.HandleFunc("GET /api/v1/admin/model-prices/catalog", s.handleV1PricingCatalog)
	mux.HandleFunc("GET /api/v1/admin/inference-reviews", s.handleInferenceReviews)
	mux.HandleFunc("GET /api/v1/admin/inference-reviews/{id}/prices", s.handleInferenceReviewPrices)
	mux.HandleFunc("POST /api/v1/admin/inference-reviews/{id}", s.handleInferenceDecision)
}

func (s *Server) platformModel(purposes ...string) llm.AIConfig {
	return operatorModel(s.deps.Config, purposes...)
}
func operatorModel(cfg *config.Config, purposes ...string) llm.AIConfig {
	purpose := "assistant"
	if len(purposes) > 0 {
		purpose = purposes[0]
	}
	v := cfg.PlatformAIConfig(purpose)
	return llm.AIConfig{APIKey: v.APIKey, BaseURL: v.BaseURL, Model: v.Model, SupportsVision: v.SupportsVision, ReasoningEffort: v.ReasoningEffort}
}

// A persisted grant cannot be silently redirected to a different model.
func operatorModelForID(cfg *config.Config, model string, purposes ...string) llm.AIConfig {
	for _, purpose := range purposes {
		v := operatorModel(cfg, purpose)
		if model != "" && v.Model == model {
			return v
		}
	}
	return llm.AIConfig{}
}

func (s *Server) mayUseTenantAI(w http.ResponseWriter, r *http.Request) bool {
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, http.StatusUnauthorized, "TENANT_CONTEXT_MISSING", "需要租户会话", nil)
		return false
	}
	if rbac.Authorize(s.rbacSubject(r), rbac.PermBYOKManage, rbac.Resource{TenantID: tc.TenantID}) != nil {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", "需要租户管理员权限", nil)
		return false
	}
	if s.billingSvc == nil {
		s.tenantAIError(w, billing.ErrInferenceConfig)
		return false
	}
	return true
}

func (s *Server) handleV1Complete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.mayUseTenantAI(w, r) {
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if !completionKey.MatchString(key) {
		writeV1Error(w, http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY", "请提供有效的 Idempotency-Key 请求头", nil)
		return
	}
	var req billing.CompletionRequest
	if err := readJSONBody(r, &req, 4<<20); err != nil {
		s.tenantAIError(w, billing.ErrInferenceInput)
		return
	}
	result, err := s.billingSvc.Complete(r.Context(), s.byokStore, s.platformModel("assistant"), req, key)
	if err != nil {
		s.tenantAIError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, result, "")
}

func (s *Server) handleV1PlatformModel(w http.ResponseWriter, r *http.Request) {
	if !s.mayUseTenantAI(w, r) {
		return
	}
	purpose := r.URL.Query().Get("purpose")
	if purpose == "" {
		purpose = "assistant"
	}
	switch purpose {
	case "assistant", "summary", "wiki", "wiki_review":
	default:
		writeV1Error(w, 400, "INVALID_AI_PURPOSE", "模型用途无效", nil)
		return
	}
	cfg := s.platformModel(purpose)
	if cfg.APIKey == "" || cfg.BaseURL == "" || cfg.Model == "" {
		writeV1OK(w, http.StatusOK, map[string]any{"price": nil}, "")
		return
	}
	price, err := s.billingSvc.ActiveModelPrice(r.Context(), "platform", cfg.Model)
	if errors.Is(err, billing.ErrUnpricedModel) {
		writeV1OK(w, http.StatusOK, map[string]any{"price": nil}, "")
		return
	}
	if err != nil {
		s.tenantAIError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, map[string]any{"price": price}, "")
}

func (s *Server) mayManagePrices(w http.ResponseWriter, r *http.Request) bool {
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermPlatformAdmin, rbac.Resource{}); err != nil {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "平台财务操作需要平台所有者权限", nil)
		return false
	}
	if s.billingSvc == nil {
		s.tenantAIError(w, billing.ErrInferenceConfig)
		return false
	}
	return true
}

func (s *Server) handleInferenceReviews(w http.ResponseWriter, r *http.Request) {
	if !s.mayManagePrices(w, r) {
		return
	}
	after := r.URL.Query().Get("after")
	if after != "" && !inferenceID.MatchString(after) {
		s.tenantAIError(w, billing.ErrInferenceInput)
		return
	}
	items, err := s.billingSvc.Reviews(r.Context(), after)
	if err != nil {
		s.tenantAIError(w, err)
		return
	}
	next := ""
	if len(items) > 50 {
		items = items[:50]
		next = items[len(items)-1].ID
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": items, "next": next}, "")
}

var inferenceID = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (s *Server) handleInferenceReviewPrices(w http.ResponseWriter, r *http.Request) {
	if !s.mayManagePrices(w, r) {
		return
	}
	id := r.PathValue("id")
	if !inferenceID.MatchString(id) {
		s.tenantAIError(w, billing.ErrCallNotFound)
		return
	}
	items, err := s.billingSvc.ReviewPrices(r.Context(), id)
	if err != nil {
		s.tenantAIError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": items}, "")
}

func (s *Server) handleInferenceDecision(w http.ResponseWriter, r *http.Request) {
	if !s.mayManagePrices(w, r) {
		return
	}
	id := r.PathValue("id")
	if !inferenceID.MatchString(id) {
		s.tenantAIError(w, billing.ErrCallNotFound)
		return
	}
	var decision billing.ReviewDecision
	if err := readJSONBody(r, &decision, 8192); err != nil {
		s.tenantAIError(w, billing.ErrEvidence)
		return
	}
	u, _ := UserFromContext(r.Context())
	if err := s.billingSvc.ResolveInference(r.Context(), id, u.UserID, decision); err != nil {
		s.tenantAIError(w, err)
		return
	}
	s.recordAudit(r, "inference.reconcile", id, decision.Action, true, "推理账务核对已完成", 0)
	writeV1OK(w, http.StatusOK, map[string]string{"id": id, "decision": decision.Action}, "")
}

func (s *Server) handleV1PublishedPrices(w http.ResponseWriter, r *http.Request) {
	if !s.mayManagePrices(w, r) {
		return
	}
	items, err := s.billingSvc.PublishedModelPrices(r.Context())
	if err != nil {
		s.tenantAIError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, map[string]any{"configured_model": s.platformModel("assistant").Model, "items": items}, "")
}

func (s *Server) handleV1PublishPrice(w http.ResponseWriter, r *http.Request) {
	if !s.mayManagePrices(w, r) {
		return
	}
	var p billing.ModelPrice
	if err := readJSONStrict(r, &p, 8192); err != nil {
		s.tenantAIError(w, billing.ErrInvalidPrice)
		return
	}
	found, err := s.isConfiguredPriceModel(p.Model)
	if err != nil {
		writeV1Error(w, http.StatusServiceUnavailable, "MODEL_CATALOG_UNAVAILABLE", "暂时无法读取模型池", nil)
		return
	}
	if !found {
		writeV1Error(w, http.StatusBadRequest, "MODEL_NOT_CONFIGURED", "请从已配置的模型中选择", nil)
		return
	}
	options, err := priceSaveOptions(r, p.PriceVersion)
	if err != nil {
		s.tenantAIError(w, err)
		return
	}
	p.Provider = "platform"
	saved, err := s.billingSvc.SaveModelPrice(r.Context(), p, options)
	if err != nil {
		s.tenantAIError(w, err)
		return
	}
	s.recordAudit(r, "model_price.publish", saved.Model, saved.PriceVersion, true, "已保存平台模型售价", 0)
	writeV1OK(w, http.StatusOK, saved, "")
}

func priceSaveOptions(r *http.Request, oldVersion string) (billing.PriceSaveOptions, error) {
	var opts billing.PriceSaveOptions
	key := r.Header.Get("Idempotency-Key")
	if key != "" && !completionKey.MatchString(key) {
		return opts, billing.ErrInvalidPrice
	}
	if key != "" {
		opts.RequestKey = "request:" + key
	} else if oldVersion != "" {
		// A cached console may still supply this field. It serves only as a
		// replay key, while the backend allocates the stored snapshot ID.
		if strings.TrimSpace(oldVersion) == "" || len(oldVersion) > 32 {
			return opts, billing.ErrInvalidPrice
		}
		opts.RequestKey = "legacy:" + oldVersion
	}

	match := strings.TrimSpace(r.Header.Get("If-Match"))
	none := strings.TrimSpace(r.Header.Get("If-None-Match"))
	switch {
	case none == "*" && match == "":
		expected := ""
		opts.Expected = &expected
	case none != "":
		return opts, billing.ErrInvalidPrice
	case match == "*":
		opts.RequireExisting = true
	case match != "":
		expected, ok := strings.CutPrefix(match, "\"")
		expected, end := strings.CutSuffix(expected, "\"")
		if !ok || !end || strings.TrimSpace(expected) == "" || len(expected) > 32 || strings.ContainsRune(expected, '"') {
			return opts, billing.ErrInvalidPrice
		}
		opts.Expected = &expected
	}
	return opts, nil
}

func (s *Server) tenantAIError(w http.ResponseWriter, err error) {
	for _, entry := range []struct {
		err    error
		status int
		code   string
	}{
		{billing.ErrInferenceInput, 400, "INVALID_INPUT"}, {billing.ErrInvalidPrice, 400, "INVALID_PRICE"},
		{billing.ErrPriceChanged, 409, "PRICE_CHANGED"},
		{billing.ErrPricePrecondition, 412, "PRICE_CHANGED"},
		{billing.ErrAwaitingReview, 502, "INFERENCE_AWAITING_REVIEW"}, {billing.ErrCallState, 409, "DECISION_CONFLICT"},
		{billing.ErrEvidence, 400, "INVALID_RECONCILIATION"}, {billing.ErrCallNotFound, 404, "CALL_NOT_FOUND"},
		{billing.ErrPriceConflict, 409, "PRICE_VERSION_CONFLICT"}, {billing.ErrCallAlreadyClaimed, 409, "CALL_ALREADY_CLAIMED"},
		{billing.ErrAIDisabled, 403, "AI_DISABLED"}, {billing.ErrInsufficientBalance, 402, "INSUFFICIENT_BALANCE"},
		{billing.ErrInflightLimitExceeded, 429, "INFLIGHT_LIMIT_EXCEEDED"}, {billing.ErrBYOKNotFound, 404, "BYOK_NOT_FOUND"},
		{billing.ErrUnpricedModel, 503, "MODEL_UNPRICED"}, {billing.ErrInferenceConfig, 503, "AI_UNAVAILABLE"},
		{billing.ErrInferenceProvider, 502, "INFERENCE_FAILED"}, {billing.ErrInferenceAccounting, 503, "SETTLEMENT_UNCONFIRMED"},
	} {
		if errors.Is(err, entry.err) {
			writeV1Error(w, entry.status, entry.code, entry.err.Error(), nil)
			return
		}
	}
	writeV1Error(w, http.StatusServiceUnavailable, "AI_SERVICE_UNAVAILABLE", "推理服务暂时不可用", nil)
}
