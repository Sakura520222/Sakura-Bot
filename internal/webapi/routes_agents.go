package webapi

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/agentruntime"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func OpenAgentRuntime(cfg *config.Config, db *database.PlatformDB, ledger *billing.Service) *agentruntime.Store {
	mode := netpolicy.DeployModeSelfHosted
	if cfg.IsSaaSMode() {
		mode = netpolicy.DeployModeSaaS
	}
	vault := billing.NewBYOKStore(db.Scoped(), resolveBYOKKeyRing(cfg, mode), mode)
	return agentruntime.New(db, database.DialectMySQL, agentPlanner(cfg, ledger, vault))
}
func agentPlanner(cfg *config.Config, ledger *billing.Service, vault *billing.BYOKStore) agentruntime.Planner {
	return func(ctx context.Context, in agentruntime.PlanInput) (agentruntime.PlanResult, error) {
		if ledger == nil {
			return agentruntime.PlanResult{}, agentruntime.ErrUnavailable
		}
		req := billing.CompletionRequest{Prompt: in.Run.Instruction, Model: in.Policy.Model, CredentialID: in.Policy.CredentialID, PriceVersion: in.Run.PriceVersion}
		res, err := ledger.CompleteAgent(ctx, vault, operatorModel(cfg, "assistant"), req, in.Key, in.Run.CommunityID, in.Run.AssetID, in.Tools, func(ctx context.Context) ([]llm.Message, error) {
			if err := in.Authorize(ctx); err != nil {
				return nil, err
			}
			return in.Messages, nil
		})
		if err != nil {
			return agentruntime.PlanResult{}, err
		}
		return agentruntime.PlanResult{Text: res.Content, Calls: res.ToolCalls}, nil
	}
}
func (s *Server) registerAgentRoutes(mux *http.ServeMux) {
	const base = "/api/v1/communities/{community_id}/agent"
	mux.HandleFunc("GET "+base, s.agentOverview)
	mux.HandleFunc("PUT "+base+"/policy", s.agentPolicy)
	mux.HandleFunc("PUT "+base+"/tag-grant", s.agentGrant)
	mux.HandleFunc("POST "+base+"/runs", s.agentStart)
	mux.HandleFunc("GET "+base+"/runs/{id}", s.agentDetail)
	mux.HandleFunc("POST "+base+"/runs/{id}/cancel", s.agentCancel)
	mux.HandleFunc("POST "+base+"/runs/{id}/decision", s.agentDecision)
}
func (s *Server) agentError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, agentruntime.ErrInput):
		writeV1Error(w, 400, "AGENT_INVALID", "Agent 参数无效", nil)
	case errors.Is(err, agentruntime.ErrDenied):
		writeV1Error(w, 403, "AGENT_DENIED", "需要此社区的有效平台成员权限", nil)
	case errors.Is(err, agentruntime.ErrMissing):
		writeV1Error(w, 404, "AGENT_NOT_FOUND", "任务、草稿或受管资产不存在", nil)
	case errors.Is(err, agentruntime.ErrConflict):
		writeV1Error(w, 409, "AGENT_CONFLICT", "策略、任务或审批状态已改变，请刷新", nil)
	default:
		writeV1Error(w, 503, "AGENT_UNAVAILABLE", "Agent 服务暂时不可用", nil)
	}
}
func (s *Server) agentStore(w http.ResponseWriter) *agentruntime.Store {
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.Agents == nil {
		s.agentError(w, agentruntime.ErrUnavailable)
	}
	return s.deps.Agents
}
func (s *Server) agentOverview(w http.ResponseWriter, r *http.Request) {
	a := s.agentStore(w)
	if a == nil {
		return
	}
	o, err := a.Overview(r.Context(), r.PathValue("community_id"))
	if err != nil {
		s.agentError(w, err)
		return
	}
	var price *billing.ModelPrice
	cfg := s.platformModel("assistant")
	if s.billingSvc != nil && cfg.APIKey != "" && cfg.Model != "" && cfg.BaseURL != "" {
		p, e := s.billingSvc.ActiveModelPrice(r.Context(), "platform", cfg.Model)
		if e == nil {
			price = &p
		} else if !errors.Is(e, billing.ErrUnpricedModel) {
			s.tenantAIError(w, e)
			return
		}
	}
	writeV1OK(w, 200, struct {
		agentruntime.Overview
		Price *billing.ModelPrice `json:"platform_price"`
	}{o, price}, "")
}
func (s *Server) agentPolicy(w http.ResponseWriter, r *http.Request) {
	a := s.agentStore(w)
	if a == nil {
		return
	}
	tc, _ := tenant.FromContext(r.Context())
	if !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) {
		s.agentError(w, agentruntime.ErrDenied)
		return
	}
	var b struct {
		Version    int    `json:"version"`
		Enabled    *bool  `json:"enabled"`
		Model      string `json:"model"`
		Credential string `json:"credential_id"`
		Max        int    `json:"max_steps"`
		Timeout    int    `json:"timeout_seconds"`
	}
	if readJSONStrict(r, &b, 8192) != nil || b.Enabled == nil {
		s.agentError(w, agentruntime.ErrInput)
		return
	}
	if *b.Enabled {
		if b.Credential != "" {
			if s.byokStore == nil {
				s.tenantAIError(w, billing.ErrInferenceConfig)
				return
			}
			list, err := s.byokStore.ListCredentials(r.Context())
			if err != nil {
				s.tenantAIError(w, err)
				return
			}
			if !slices.ContainsFunc(list, func(c billing.BYOKCredential) bool { return c.ID == b.Credential && c.Enabled }) {
				s.tenantAIError(w, billing.ErrBYOKNotFound)
				return
			}
		} else {
			cfg := s.platformModel("assistant")
			if s.billingSvc == nil || cfg.Model == "" || cfg.Model != b.Model || cfg.APIKey == "" || cfg.BaseURL == "" {
				s.tenantAIError(w, billing.ErrInferenceConfig)
				return
			}
			if _, err := s.billingSvc.ActiveModelPrice(r.Context(), "platform", b.Model); err != nil {
				s.tenantAIError(w, err)
				return
			}
		}
	}
	if err := a.Configure(r.Context(), r.PathValue("community_id"), agentruntime.Policy{Version: b.Version, Enabled: *b.Enabled, Model: b.Model, CredentialID: b.Credential, MaxSteps: b.Max, Timeout: b.Timeout}); err != nil {
		s.agentError(w, err)
		return
	}
	writeV1OK(w, 200, map[string]bool{"saved": true}, "")
}
func (s *Server) agentGrant(w http.ResponseWriter, r *http.Request) {
	a := s.agentStore(w)
	if a == nil {
		return
	}
	var b struct {
		Version int       `json:"version"`
		Tags    *[]string `json:"tags"`
	}
	if readJSONStrict(r, &b, 8192) != nil || b.Tags == nil {
		s.agentError(w, agentruntime.ErrInput)
		return
	}
	if err := a.GrantTags(r.Context(), r.PathValue("community_id"), b.Version, *b.Tags); err != nil {
		s.agentError(w, err)
		return
	}
	writeV1OK(w, 200, map[string]bool{"saved": true}, "")
}
func (s *Server) agentStart(w http.ResponseWriter, r *http.Request) {
	a := s.agentStore(w)
	if a == nil {
		return
	}
	var b agentruntime.StartRequest
	if readJSONStrict(r, &b, 16384) != nil {
		s.agentError(w, agentruntime.ErrInput)
		return
	}
	if s.billingSvc == nil {
		s.tenantAIError(w, billing.ErrInferenceConfig)
		return
	}
	account, err := s.billingSvc.EnsureAccount(r.Context())
	if err != nil {
		s.tenantAIError(w, err)
		return
	}
	if !account.AIEnabled {
		s.tenantAIError(w, billing.ErrAIDisabled)
		return
	}
	id, err := a.Start(r.Context(), r.PathValue("community_id"), r.Header.Get("Idempotency-Key"), b)
	if err != nil {
		s.agentError(w, err)
		return
	}
	writeV1OK(w, 202, map[string]string{"id": id}, "")
}
func (s *Server) agentDetail(w http.ResponseWriter, r *http.Request) {
	a := s.agentStore(w)
	if a == nil {
		return
	}
	d, err := a.Detail(r.Context(), r.PathValue("community_id"), r.PathValue("id"))
	if err != nil {
		s.agentError(w, err)
		return
	}
	d.TelegramURL = s.agentTelegramApprovalURL(r.Context(), d)
	writeV1OK(w, 200, d, "")
}

var agentBotUsername = regexp.MustCompile(`^[A-Za-z0-9_]{5,32}$`)

func (s *Server) agentTelegramApprovalURL(ctx context.Context, d agentruntime.Detail) string {
	identity := s.deps.AgentApprovalBotIdentity
	if identity == nil || !d.CanApprove || !d.LinkedTelegram || len(d.Steps) == 0 || d.Run.Deadline <= time.Now().UnixMilli() {
		return ""
	}
	ref := agentruntime.TelegramRef(d.Run, d.Steps[len(d.Steps)-1])
	if ref == "" {
		return ""
	}
	bot, name := identity(ctx)
	if bot <= 0 || !agentBotUsername.MatchString(name) || d.Run.Deadline <= time.Now().UnixMilli() {
		return ""
	}
	return "https://t.me/" + name + "?start=ag_" + ref
}

func (s *Server) agentCancel(w http.ResponseWriter, r *http.Request) {
	a := s.agentStore(w)
	if a == nil {
		return
	}
	if err := a.Cancel(r.Context(), r.PathValue("community_id"), r.PathValue("id")); err != nil {
		s.agentError(w, err)
		return
	}
	writeV1OK(w, 200, map[string]bool{"cancelled": true}, "")
}
func (s *Server) agentDecision(w http.ResponseWriter, r *http.Request) {
	a := s.agentStore(w)
	if a == nil {
		return
	}
	var b struct {
		Step    int   `json:"step"`
		Approve *bool `json:"approve"`
	}
	if readJSONStrict(r, &b, 2048) != nil || b.Approve == nil || b.Step < 1 {
		s.agentError(w, agentruntime.ErrInput)
		return
	}
	if err := a.Decide(r.Context(), r.PathValue("community_id"), r.PathValue("id"), b.Step, *b.Approve); err != nil {
		s.agentError(w, err)
		return
	}
	writeV1OK(w, 200, map[string]bool{"approved": *b.Approve}, "")
}
