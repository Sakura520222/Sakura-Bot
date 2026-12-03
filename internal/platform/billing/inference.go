package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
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
	ToolCalls    []llm.ToolCall `json:"-"`
	Content      string         `json:"content"`
	Model        string         `json:"model"`
	FinishReason string         `json:"finish_reason,omitempty"`
	Usage        llm.Usage      `json:"usage"`
	Settlement   *SettleResult  `json:"settlement"`
}

// ChannelResultCheckpoint persists a channel result in the same transaction
// as the provider usage receipt, before the wallet is settled.
type ChannelResultCheckpoint func(context.Context, *database.TenantTx, string, Completion) error

type completionOptions struct {
	exactKey      bool
	singleAttempt bool
	checkpoint    ChannelResultCheckpoint
}

// Complete dispatches one explicitly requested tenant operation, then settles in a
// separate cancellation scope so disconnecting the HTTP client cannot skip the ledger.
func (s *Service) Complete(ctx context.Context, vault *BYOKStore, platform llm.AIConfig, req CompletionRequest, idem string) (*Completion, error) {
	return s.complete(ctx, vault, platform, req, idem, SettleRequest{FeatureCode: "ai_completion"}, nil, nil, nil, completionOptions{})
}

const (
	ChannelSummary  = "channel_summary"
	ChannelQuestion = "channel_question"
	SmartForward    = "smart_forward"
	SharedQuestion  = "shared_question"
)

// CompleteChannel admits the tenant and claims the idempotency key before any
// potentially paid retrieval. The server builds its messages from authorized sources.
func (s *Service) CompleteChannel(ctx context.Context, vault *BYOKStore, platform llm.AIConfig, req CompletionRequest, idem string, chat tenant.ManagedChat, feature string, prepare func(context.Context) ([]llm.Message, error), checkpoint ...ChannelResultCheckpoint) (*Completion, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	if chat.TenantID != tid || !chat.Enabled || chat.ChatType != tenant.ChatTypeChannel || chat.ID == "" || chat.CommunityID == "" || (feature != ChannelSummary && feature != ChannelQuestion && feature != SmartForward) || prepare == nil {
		return nil, ErrInferenceInput
	}
	var opts completionOptions
	switch len(checkpoint) {
	case 0:
	case 1:
		opts.checkpoint = checkpoint[0]
	default:
		return nil, ErrInferenceInput
	}
	return s.complete(ctx, vault, platform, req, idem, SettleRequest{FeatureCode: feature, CommunityID: chat.CommunityID, ManagedChatID: chat.ID}, prepare, nil, nil, opts)
}

// CompleteShared always bills the authenticated requesting tenant. Origin tenants
// contribute evidence under explicit grants and never supply the completion credential.
func (s *Service) CompleteShared(ctx context.Context, vault *BYOKStore, platform llm.AIConfig, req CompletionRequest, idem string, prepare func(context.Context) ([]llm.Message, error), verify func(context.Context) error) (*Completion, error) {
	if prepare == nil || verify == nil {
		return nil, ErrInferenceInput
	}
	return s.complete(ctx, vault, platform, req, idem, SettleRequest{FeatureCode: SharedQuestion}, prepare, nil, verify, completionOptions{})
}

func (s *Service) CompleteAgent(ctx context.Context, vault *BYOKStore, platform llm.AIConfig, req CompletionRequest, idem, cid, asset string, tools json.RawMessage, prepare func(context.Context) ([]llm.Message, error)) (*Completion, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	if tc.CommunityID != cid || cid == "" || asset == "" || len(tools) == 0 || prepare == nil {
		return nil, ErrInferenceInput
	}
	return s.complete(ctx, vault, platform, req, idem, SettleRequest{FeatureCode: "agent_step", CommunityID: cid, ManagedChatID: asset}, prepare, tools, nil, completionOptions{})
}

func (s *Service) complete(ctx context.Context, vault *BYOKStore, platform llm.AIConfig, req CompletionRequest, idem string, settle SettleRequest, prepare func(context.Context) ([]llm.Message, error), tools json.RawMessage, verify func(context.Context) error, opts completionOptions) (*Completion, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Prompt) == "" || len(idem) == 0 || len(idem) > 112 {
		return nil, ErrInferenceInput
	}
	if !opts.exactKey {
		idem = "completion:" + idem
	}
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
		if cfg.Model == "" || cfg.BaseURL == "" || (settle.FeatureCode != SmartForward && cfg.APIKey == "") {
			return nil, ErrInferenceConfig
		}
		if _, err := netpolicy.ParseHTTPURL(cfg.BaseURL); err != nil {
			return nil, ErrInferenceConfig
		}
		options = append(options, llm.WithHTTPClient(platformHTTPClient))
		price, err = s.ActiveModelPrice(ctx, provider, cfg.Model)
		if settle.FeatureCode == SmartForward && errors.Is(err, ErrUnpricedModel) && req.PriceVersion == "" {
			mode = BillingModeUnpriced
		} else if err != nil {
			return nil, err
		}
		if ((settle.FeatureCode == SmartForward || req.PriceVersion != "") && req.PriceVersion != price.PriceVersion) ||
			(model != "" && model != cfg.Model) {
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
	settle.IdempotencyKey, settle.ActorUserID, settle.BillingMode = idem, tc.ActorID, mode
	settle.Provider, settle.Model, settle.Price = provider, cfg.Model, price
	claim, err := s.admit(ctx, AdmitRequest{IdempotencyKey: idem, Model: cfg.Model, BillingMode: mode, MinReserveMicros: price.MinReserveMicros}, &settle)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	messages := []llm.Message{{Role: "user", Content: &req.Prompt}}
	if prepare != nil {
		messages, err = prepare(callCtx)
		if err != nil || len(messages) == 0 {
			closeCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer finish()
			now := s.nowFn().Format(callTimeLayout)
			closeErr := changedCall(s.scoped.ExecContext(closeCtx, `UPDATE billing_inference_calls SET state='voiding',retry_at=?,updated_at=?
				WHERE tenant_id=? AND id=? AND state='admitted'`, now, now, tc.TenantID, claim.ExposureID))
			if closeErr == nil {
				_, closeErr = s.finishCall(closeCtx, inferenceCall{id: claim.ExposureID, tenantID: tc.TenantID, state: "voiding", request: settle})
			}
			if closeErr != nil {
				return nil, fmt.Errorf("%w: %w", ErrInferenceAccounting, closeErr)
			}
			if err == nil {
				err = ErrInferenceInput
			}
			return nil, err
		}
	}
	if err := changedCall(s.scoped.ExecContext(ctx, `UPDATE billing_inference_calls SET state='sending',updated_at=?
		WHERE tenant_id=? AND id=? AND state='admitted'`, s.nowFn().Format(callTimeLayout), tc.TenantID, claim.ExposureID)); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInferenceAccounting, err)
	}
	go s.renewWhileRunning(callCtx, tc.TenantID, claim.ExposureID, cancel)
	client := llm.NewClient(llm.AIConfigFunc(func() llm.AIConfig { return cfg }), options...)
	res, upstreamErr := client.CompleteChat(callCtx, llm.CompleteRequest{
		ClientRequestID: claim.ExposureID, Messages: messages, Tools: tools, BeforeSend: verify,
		SingleAttempt: settle.FeatureCode == SmartForward || opts.singleAttempt,
	})
	cancel()
	finalCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer finish()
	state := "ready"
	var measured *llm.Usage
	var interrupted *llm.IncompleteStreamError
	var apiErr *llm.APIError
	var rejected *llm.BeforeSendError
	switch {
	case upstreamErr == nil:
		measured = &res.Usage
	case errors.As(upstreamErr, &rejected):
		state = "voiding"
	case errors.As(upstreamErr, &interrupted) && interrupted.Unconfirmed:
		state = "review"
	case errors.As(upstreamErr, &interrupted):
		measured = &interrupted.Usage
	case errors.As(upstreamErr, &apiErr) && (apiErr.StatusCode >= 500 || apiErr.StatusCode == http.StatusRequestTimeout):
		state = "review"
	default:
		state = "voiding"
	}
	if measured != nil && (measured.ReasoningTokens < 0 || measured.AudioTokens < 0 || measured.ImageTokens < 0 || CalculateCostMicros(*measured, price) < 0) {
		state = "review"
		measured = nil
	}
	var result Completion
	var receipt func(*database.TenantTx) error
	if upstreamErr == nil && state == "ready" {
		result = Completion{
			Content: res.Content, ToolCalls: res.ToolCalls, Model: cfg.Model, FinishReason: res.FinishReason, Usage: res.Usage,
		}
		if opts.checkpoint != nil {
			receipt = func(tx *database.TenantTx) error { return opts.checkpoint(finalCtx, tx, claim.ExposureID, result) }
		}
	}
	if err := s.stageOutcome(finalCtx, tc.TenantID, claim.ExposureID, state, measured, receipt); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInferenceAccounting, err)
	}
	if state == "review" {
		return nil, ErrAwaitingReview
	}
	if measured != nil {
		settle.Usage = *measured
	}
	settled, err := s.finishCall(finalCtx, inferenceCall{id: claim.ExposureID, tenantID: tc.TenantID, state: state, request: settle})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInferenceAccounting, err)
	}
	if rejected != nil {
		return nil, rejected.Cause
	}
	if upstreamErr != nil {
		return nil, ErrInferenceProvider
	}
	result.Settlement = settled
	return &result, nil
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
			if err == nil {
				result, err = s.scoped.ExecContext(renewCtx, `UPDATE billing_inference_calls SET retry_at=? WHERE tenant_id=? AND id=? AND state='sending'`, until, tenantID, exposureID)
			}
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
