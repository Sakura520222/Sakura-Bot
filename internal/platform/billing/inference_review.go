package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type InferenceReview struct {
	ID                string `json:"id"`
	TenantID          string `json:"tenant_id"`
	BillingMode       string `json:"billing_mode"`
	Model             string `json:"model,omitempty"`
	NeedsPriceVersion bool   `json:"needs_price_version"`
	CreatedAt         string `json:"created_at"`
}

type ReviewPrice struct {
	ModelPrice
	CreatedAt string `json:"created_at"`
}

// The operator supplies a global accounting reference. Always derive the
// tenant from storage before reading or settling the call.
func (s *Service) inferenceTenant(ctx context.Context, id string) (string, error) {
	var tid string
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id FROM billing_inference_calls WHERE id=?`, id).Scan(&tid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrCallNotFound
	}
	return tid, err
}

// ReviewPrices supplies the price that was in force when an old call was
// accepted. New calls already carry their price snapshot.
func (s *Service) ReviewPrices(ctx context.Context, id string) ([]ReviewPrice, error) {
	tid, err := s.inferenceTenant(ctx, id)
	if err != nil {
		return nil, err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	var state, mode, model, acceptedAt string
	var snapshotMissing bool
	row, err := s.scoped.QueryRowContext(ctx, `SELECT state,billing_mode,model,price_json IS NULL,CAST(created_at AS CHAR)
		FROM billing_inference_calls WHERE tenant_id=? AND id=?`, tid, id)
	if err != nil {
		return nil, err
	}
	err = row.Scan(&state, &mode, &model, &snapshotMissing, &acceptedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCallNotFound
	}
	if err != nil {
		return nil, err
	}
	if state != "review" {
		return nil, ErrCallState
	}
	if mode != BillingModePlatform || !snapshotMissing || model == "" {
		return []ReviewPrice{}, nil
	}
	var item ReviewPrice
	err = s.platform.Raw().QueryRowContext(ctx, "SELECT "+priceColumns+",CAST(created_at AS CHAR) FROM model_prices WHERE provider='platform' AND "+
		s.priceModelKey()+`=? AND active=TRUE AND created_at<=?
		ORDER BY created_at DESC,id DESC LIMIT 1`, model, acceptedAt).Scan(append(item.scanColumns(), &item.CreatedAt)...)
	if errors.Is(err, sql.ErrNoRows) {
		return []ReviewPrice{}, nil
	}
	if err != nil {
		return nil, err
	}
	if when, ok := parseDBTime(item.CreatedAt); ok {
		item.CreatedAt = when.Format(time.DateTime)
	}
	return []ReviewPrice{item}, nil
}

// Reviews returns the financial exception queue. Tenant actor IDs, idempotency keys,
// BYOK provider/model names, prompts, and responses are outside this platform view.
func (s *Service) Reviews(ctx context.Context, after string) ([]InferenceReview, error) {
	rows, err := s.platform.Raw().QueryContext(ctx, `SELECT id,tenant_id,billing_mode,
		CASE WHEN billing_mode='platform' THEN model ELSE '' END,
		CASE WHEN billing_mode='platform' AND price_json IS NULL THEN 1 ELSE 0 END,CAST(created_at AS CHAR)
		FROM billing_inference_calls WHERE state='review' AND id>? ORDER BY id LIMIT 51`, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]InferenceReview, 0)
	for rows.Next() {
		var r InferenceReview
		if err = rows.Scan(&r.ID, &r.TenantID, &r.BillingMode, &r.Model, &r.NeedsPriceVersion, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type ConfirmedUsage struct {
	Input      int `json:"input_tokens"`
	Output     int `json:"output_tokens"`
	CacheRead  int `json:"cache_read_tokens"`
	CacheWrite int `json:"cache_write_tokens"`
	Reasoning  int `json:"reasoning_tokens"`
	Image      int `json:"image_tokens"`
	Audio      int `json:"audio_tokens"`
}

func (c ConfirmedUsage) usage() (llm.Usage, error) {
	for _, count := range []int{c.Input, c.Output, c.CacheRead, c.CacheWrite, c.Reasoning, c.Image, c.Audio} {
		if count < 0 || count > 1_000_000_000 {
			return llm.Usage{}, ErrEvidence
		}
	}
	if c.Input+c.Output == 0 || c.CacheRead > c.Input || c.Reasoning > c.Output || c.Image > c.Input || c.Audio > c.Input {
		return llm.Usage{}, ErrEvidence
	}
	return llm.Usage{PromptTokens: c.Input, CompletionTokens: c.Output, TotalTokens: c.Input + c.Output,
		CacheReadTokens: c.CacheRead, CacheWriteTokens: c.CacheWrite, ReasoningTokens: c.Reasoning, ImageTokens: c.Image, AudioTokens: c.Audio, Source: llm.UsageSourceProvider}, nil
}

type ReviewDecision struct {
	Action       string          `json:"action"`
	EvidenceRef  string          `json:"evidence_ref"`
	PriceVersion string          `json:"price_version,omitempty"`
	Usage        *ConfirmedUsage `json:"usage,omitempty"`
}

var evidenceID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:-]{0,127}$`)

func (s *Service) ResolveInference(ctx context.Context, id, reviewer string, d ReviewDecision) error {
	if strings.TrimSpace(reviewer) == "" || !evidenceID.MatchString(d.EvidenceRef) || (d.Action != "settle" && d.Action != "waive") ||
		(d.Action == "settle") != (d.Usage != nil) || (d.Action == "waive" && d.PriceVersion != "") {
		return ErrEvidence
	}
	tid, err := s.inferenceTenant(ctx, id)
	if err != nil {
		return err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	c, err := s.readCall(ctx, id)
	if err != nil {
		return err
	}
	var usage llm.Usage
	next := "voiding"
	if d.Usage != nil {
		usage, err = d.Usage.usage()
		if err != nil {
			return err
		}
		next = "ready"
	}
	replay := func(c inferenceCall) error {
		if c.decision != d.Action || c.evidence != d.EvidenceRef || c.request.Usage != usage ||
			(d.PriceVersion != "" && c.request.Price.PriceVersion != d.PriceVersion) {
			return ErrCallState
		}
		if c.state == "settled" || c.state == "voided" {
			return nil
		}
		_, err = s.finishCall(ctx, c)
		return err
	}
	if c.decision != "" {
		return replay(c)
	}
	if c.state != "review" {
		return ErrCallState
	}
	price := c.request.Price
	if next == "ready" && c.request.BillingMode == BillingModePlatform && !c.hasPrice {
		prices, err := s.ReviewPrices(ctx, id)
		if err != nil {
			return err
		}
		if len(prices) != 1 || prices[0].PriceVersion != d.PriceVersion {
			return ErrEvidence
		}
		price = prices[0].ModelPrice
	} else if d.PriceVersion != "" && d.PriceVersion != price.PriceVersion {
		return ErrEvidence
	}
	var storedUsage any
	if d.Usage != nil {
		if CalculateCostMicros(usage, price) < 0 {
			return ErrEvidence
		}
		raw, err := json.Marshal(usage)
		if err != nil {
			return err
		}
		storedUsage = string(raw)
	}
	snapshot, err := json.Marshal(price)
	if err != nil {
		return err
	}
	now := s.nowFn().Format(callTimeLayout)
	err = changedCall(s.scoped.ExecContext(ctx, `UPDATE billing_inference_calls SET state=?,evidence_ref=?,decision=?,resolved_by=?,price_json=?,usage_json=?,retry_at=?,updated_at=?
		WHERE tenant_id=? AND id=? AND state='review' AND decision=''`, next, d.EvidenceRef, d.Action, reviewer, string(snapshot), storedUsage, now, now, tid, id))
	if errors.Is(err, ErrCallState) {
		winner, readErr := s.readCall(ctx, id)
		if readErr != nil {
			return readErr
		}
		return replay(winner)
	}
	if err != nil {
		return err
	}
	c.state = next
	c.request.Price = price
	c.request.Usage = usage
	_, err = s.finishCall(ctx, c)
	return err
}
