package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const callTimeLayout = "2006-01-02 15:04:05.000000"

var (
	ErrCallState      = errors.New("推理请求的处理状态已改变")
	ErrCallNotFound   = errors.New("没有这笔推理请求")
	ErrEvidence       = errors.New("对账依据、用量或历史报价无效")
	ErrAwaitingReview = errors.New("上游处理结果待对账")
)

func recordAdmittedCall(ctx context.Context, tx *database.TenantTx, id string, req SettleRequest, now, expires string) error {
	price, err := json.Marshal(req.Price)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO billing_inference_calls
		(id,tenant_id,actor_id,billing_mode,provider,model,price_json,feature_code,community_id,managed_chat_id,state,retry_at,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,'admitted',?,?,?)`, id, tx.TenantID(), req.ActorUserID, req.BillingMode, req.Provider, req.Model, string(price), req.FeatureCode, req.CommunityID, req.ManagedChatID, expires, now, now)
	return err
}

type inferenceCall struct {
	id, tenantID, state, evidence, decision, resolvedBy string
	hasPrice                                            bool
	request                                             SettleRequest
}

func (s *Service) readCall(ctx context.Context, id string) (inferenceCall, error) {
	tid, err := s.scoped.TenantID(ctx)
	if err != nil {
		return inferenceCall{}, err
	}
	row, err := s.scoped.QueryRowContext(ctx, `SELECT c.id,c.tenant_id,c.state,c.evidence_ref,c.decision,c.resolved_by,
		e.idempotency_key,c.actor_id,c.billing_mode,c.provider,c.model,c.price_json,c.usage_json,c.feature_code,c.community_id,c.managed_chat_id
		FROM billing_inference_calls c JOIN billing_exposures e ON e.id=c.id AND e.tenant_id=c.tenant_id
		WHERE c.tenant_id=? AND c.id=?`, tid, id)
	if err != nil {
		return inferenceCall{}, err
	}
	var c inferenceCall
	var price, usage []byte
	r := &c.request
	err = row.Scan(&c.id, &c.tenantID, &c.state, &c.evidence, &c.decision, &c.resolvedBy,
		&r.IdempotencyKey, &r.ActorUserID, &r.BillingMode, &r.Provider, &r.Model, &price, &usage, &r.FeatureCode, &r.CommunityID, &r.ManagedChatID)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrCallNotFound
	}
	if err != nil {
		return c, err
	}
	c.hasPrice = len(price) > 0
	if c.hasPrice {
		if err = json.Unmarshal(price, &r.Price); err != nil {
			return c, err
		}
	}
	if len(usage) > 0 {
		err = json.Unmarshal(usage, &r.Usage)
	}
	return c, err
}

func changedCall(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrCallState
	}
	return err
}

// stageOutcome persists only accounting metadata. Prompt, model output and credentials never enter the journal.
func (s *Service) stageOutcome(ctx context.Context, tenantID, id, state string, u *llm.Usage, receipt ...func(*database.TenantTx) error) error {
	var usage any
	if u != nil {
		raw, err := json.Marshal(u)
		if err != nil {
			return err
		}
		usage = string(raw)
	}
	now := s.nowFn().Format(callTimeLayout)
	// A late provider result may rescue an orphan before a human takes a decision.
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		const stageSQL = `UPDATE billing_inference_calls SET state=?,usage_json=?,retry_at=?,updated_at=?
			WHERE tenant_id=? AND id=? AND state IN ('sending','review') AND decision=''`
		if len(receipt) > 0 && receipt[0] != nil {
			err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
				if e := changedCall(tx.ExecContext(ctx, stageSQL, state, usage, now, now, tenantID, id)); e != nil {
					return e
				}
				return receipt[0](tx)
			})
		} else {
			err = changedCall(s.scoped.ExecContext(ctx, stageSQL, state, usage, now, now, tenantID, id))
		}
		if err == nil || ctx.Err() != nil {
			return err
		}
		if errors.Is(err, ErrCallState) {
			// The first commit's acknowledgment may have been lost before this retry.
			c, readErr := s.readCall(ctx, id)
			if readErr != nil {
				return readErr
			}
			if c.decision == "" && (c.state == state || state == "ready" && c.state == "settled" || state == "voiding" && c.state == "voided") &&
				(u == nil || *u == c.request.Usage) {
				return nil
			}
			return err
		}
		if attempt < 2 {
			select {
			case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return err
}

// finishCall can be retried after either the money transaction or the final status update committed.
// Neither this method nor recovery has access to a model client.
func (s *Service) finishCall(ctx context.Context, c inferenceCall) (*SettleResult, error) {
	var result *SettleResult
	var err error
	var final string
	switch c.state {
	case "ready":
		result, err = s.SettleUsage(ctx, c.request)
		final = "settled"
	case "voiding":
		err = s.ReleaseExposure(ctx, c.request.IdempotencyKey)
		final = "voided"
	default:
		return nil, ErrCallState
	}
	if err != nil {
		return nil, err
	}
	_, err = s.scoped.ExecContext(ctx, `UPDATE billing_inference_calls SET state=?,updated_at=? WHERE tenant_id=? AND id=? AND state=?`,
		final, s.nowFn().Format(callTimeLayout), c.tenantID, c.id, c.state)
	return result, err
}

func (s *Service) recoverCall(ctx context.Context, id, tenantID, state string) error {
	now := s.nowFn()
	next := state
	switch state {
	case "admitted":
		next = "voiding" // no dispatch was permitted
	case "sending":
		next = "review" // provider receipt cannot be proven
	}
	if state == "sending" {
		// Old binaries can still finish an already dispatched V9 call while the migration runs.
		// Reuse the ledger's proof rather than opening an exception that could be waived in error.
		var known bool
		row, err := s.scoped.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_exposures e
			JOIN ai_usage_records u ON u.tenant_id=e.tenant_id AND u.idempotency_key=e.idempotency_key
			WHERE e.tenant_id=? AND e.id=?)`, tenantID, id)
		if err != nil {
			return err
		}
		if err = row.Scan(&known); err != nil {
			return err
		}
		if known {
			next = "settled"
		}
	}
	// A bounded retry lease allows multiple workers and prevents a bad row from blocking later ones.
	err := changedCall(s.scoped.ExecContext(ctx, `UPDATE billing_inference_calls SET state=?,retry_at=?,updated_at=?
		WHERE tenant_id=? AND id=? AND state=? AND retry_at<=?`, next, now.Add(time.Minute).Format(callTimeLayout), now.Format(callTimeLayout),
		tenantID, id, state, now.Format(callTimeLayout)))
	if errors.Is(err, ErrCallState) {
		return nil
	}
	if err != nil || next == "review" || next == "settled" {
		return err
	}
	c, err := s.readCall(ctx, id)
	if err != nil {
		return err
	}
	if c.state != next {
		return nil
	}
	_, err = s.finishCall(ctx, c)
	return err
}

func (s *Service) RecoverInference(ctx context.Context) error {
	rows, err := s.platform.Raw().QueryContext(ctx, `SELECT id,tenant_id,state FROM billing_inference_calls
		WHERE state IN ('admitted','sending','ready','voiding') AND retry_at<=? ORDER BY retry_at,id LIMIT 64`, s.nowFn().Format(callTimeLayout))
	if err != nil {
		return err
	}
	type dueCall struct{ id, tenantID, state string }
	var batch []dueCall
	for rows.Next() {
		var c dueCall
		if err := rows.Scan(&c.id, &c.tenantID, &c.state); err != nil {
			rows.Close()
			return err
		}
		batch = append(batch, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var first error
	for _, c := range batch {
		workCtx := tenant.WithContext(ctx, tenant.Context{TenantID: c.tenantID})
		if err := s.recoverCall(workCtx, c.id, c.tenantID, c.state); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (s *Service) RunInferenceRecovery(ctx context.Context, log *slog.Logger) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.RecoverInference(ctx); err != nil && ctx.Err() == nil {
			log.Warn("推理账务恢复失败", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
