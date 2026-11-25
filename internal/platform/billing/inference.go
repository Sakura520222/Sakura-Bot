package billing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	ErrCallAlreadyClaimed  = errors.New("该请求已受理")
	ErrInferenceConfig     = errors.New("平台推理模型尚未配置")
	ErrInferenceInput      = errors.New("推理请求参数无效")
	ErrInferenceProvider   = errors.New("模型服务未能完成请求")
	ErrInferenceAccounting = errors.New("暂时无法确认用量结算")
	ErrPriceChanged        = errors.New("模型价格已变更，请刷新报价后重试")
)

var platformHTTPClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}}

// CompletionRequest contains only the options selectable by a tenant.
// Platform credentials, provider, model and price always come from the deployment.
type CompletionRequest struct {
	PriceVersion string `json:"price_version,omitempty"`
	Prompt       string `json:"prompt"`
	CredentialID string `json:"credential_id"`
	Model        string `json:"model"` // required for BYOK, optionally pins a displayed platform quote
}

type Completion struct {
	Content    string        `json:"content"`
	Model      string        `json:"model"`
	Usage      llm.Usage     `json:"usage"`
	Settlement *SettleResult `json:"settlement"`
}

// Complete dispatches one explicitly requested tenant operation, then settles in a
// separate cancellation scope so disconnecting the HTTP client cannot skip the ledger.
func (s *Service) Complete(ctx context.Context, vault *BYOKStore, platform llm.AIConfig, req CompletionRequest, idem string) (*Completion, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Prompt) == "" || len(idem) == 0 || len(idem) > 112 {
		return nil, ErrInferenceInput
	}
	idem = "completion:" + idem
	credential := strings.TrimSpace(req.CredentialID)
	model := strings.TrimSpace(req.Model)
	if (credential != "" && model == "") || len(model) > 128 || len(credential) > 32 {
		return nil, ErrInferenceInput
	}
	cfg := platform
	var price ModelPrice
	mode, provider := BillingModePlatform, "platform"
	var options []llm.Option
	if credential == "" {
		if cfg.Model == "" || cfg.APIKey == "" || cfg.BaseURL == "" {
			return nil, ErrInferenceConfig
		}
		if _, err := netpolicy.ParseHTTPURL(cfg.BaseURL); err != nil {
			return nil, ErrInferenceConfig
		}
		options = append(options, llm.WithHTTPClient(platformHTTPClient))
		price, err = s.ActiveModelPrice(ctx, provider, cfg.Model)
		if err != nil {
			return nil, err
		}
		if (req.PriceVersion != "" && req.PriceVersion != price.PriceVersion) || (model != "" && model != cfg.Model) {
			return nil, ErrPriceChanged
		}
	} else {
		if vault == nil {
			return nil, ErrInferenceConfig
		}
		mode = BillingModeBYOK
		cfg = llm.AIConfig{Model: model}
		provider, cfg.BaseURL, cfg.APIKey, _, err = vault.resolve(ctx, credential)
		if err != nil {
			return nil, err
		}
		policy := vault.OutboundMode(tc.TenantID)
		cfg.BaseURL, err = netpolicy.ValidateBYOKEndpoint(cfg.BaseURL, policy)
		if err != nil {
			return nil, ErrInferenceInput
		}
		client := netpolicy.NewBYOKHTTPClient(policy, llm.DefaultResponseHdrTimeout, nil)
		client.Timeout = 0 // SSE has its own idle deadline. Active generations may run longer.
		defer client.CloseIdleConnections()
		options = append(options, llm.WithHTTPClient(client))
	}
	claim, err := s.admit(ctx, AdmitRequest{IdempotencyKey: idem, Model: cfg.Model, BillingMode: mode, MinReserveMicros: price.MinReserveMicros}, true)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if claim.ReservedMicros > 0 {
		go s.renewWhileRunning(callCtx, tc.TenantID, claim.ExposureID, cancel)
	}
	client := llm.NewClient(llm.AIConfigFunc(func() llm.AIConfig { return cfg }), options...)
	res, upstreamErr := client.CompleteChat(callCtx, llm.CompleteRequest{Messages: []llm.Message{{Role: "user", Content: &req.Prompt}}})
	cancel()
	finalCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer finish()
	var usage llm.Usage
	var interrupted *llm.IncompleteStreamError
	switch {
	case upstreamErr == nil:
		usage = res.Usage
	case errors.As(upstreamErr, &interrupted):
		usage = interrupted.Usage
	default:
		if err := s.ReleaseExposure(finalCtx, idem); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInferenceAccounting, err)
		}
		return nil, ErrInferenceProvider
	}
	settle := SettleRequest{IdempotencyKey: idem, ActorUserID: tc.ActorID,
		FeatureCode: "ai_completion", BillingMode: mode, Provider: provider, Model: cfg.Model, Price: price, Usage: usage}
	var settled *SettleResult
	for attempt := 0; attempt < 3; attempt++ {
		settled, err = s.SettleUsage(finalCtx, settle)
		if err == nil || finalCtx.Err() != nil {
			break
		}
		select {
		case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
		case <-finalCtx.Done():
		}
	}
	if err != nil {
		slog.Error("tenant AI usage settlement failed", "tenant_id", tc.TenantID, "exposure_id", claim.ExposureID, "model", cfg.Model,
			"price_version", price.PriceVersion, "usage", usage, "error", err)
		return nil, fmt.Errorf("%w: %w", ErrInferenceAccounting, err)
	}
	if upstreamErr != nil {
		return nil, ErrInferenceProvider
	}
	return &Completion{Content: res.Content, Model: cfg.Model, Usage: usage, Settlement: settled}, nil
}

func (s *Service) renewWhileRunning(ctx context.Context, tenantID, exposureID string, cancel context.CancelFunc) {
	ticker := time.NewTicker(DefaultExposureTTL / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			renewCtx, done := context.WithTimeout(ctx, 10*time.Second)
			until := s.nowFn().Add(DefaultExposureTTL).Format("2006-01-02 15:04:05.000000")
			result, err := s.scoped.ExecContext(renewCtx,
				`UPDATE billing_exposures SET expires_at = ? WHERE tenant_id = ? AND id = ? AND status = 'open'`, until, tenantID, exposureID)
			done()
			if err == nil {
				var count int64
				if count, err = result.RowsAffected(); err == nil && count == 1 {
					continue
				}
			}
			cancel()
			return
		}
	}
}
