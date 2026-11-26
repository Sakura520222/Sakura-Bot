package wikibuild

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
)

type work struct {
	Job
	tid, cid, space, actor, fence string
	input                         Input
	refs                          []wikispaces.Evidence
}

const liveStates = "('queued','generating','reviewing','saving')"

func (s *Service) claim(ctx context.Context) (work, error) {
	var j work
	var raw, refs []byte
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return j, e
	}
	defer tx.Rollback()
	dest := append(j.dest(), &j.tid, &j.cid, &j.space, &j.actor, &raw, &refs)
	//nolint:tenantsql // Multi-tenant job scheduler locks one row and derives its tenant from storage.
	e = tx.QueryRowContext(ctx, "SELECT "+columns+",tenant_id,community_id,space_id,actor_id,input_json,evidence_json FROM wiki_space_builds WHERE state IN "+liveStates+" AND due_at<=UNIX_TIMESTAMP() AND lease_until<=UNIX_TIMESTAMP() ORDER BY due_at,created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED").Scan(dest...)
	if e != nil {
		return j, e
	}
	if e = json.Unmarshal(raw, &j.input); e != nil {
		return j, e
	}
	if e = json.Unmarshal(refs, &j.refs); e != nil {
		return j, e
	}
	j.fence = database.NewUUIDv7Hex()
	if j.State == "queued" {
		j.State = "generating"
	}
	_, e = tx.ExecContext(ctx, "UPDATE wiki_space_builds SET state=?,fence=?,lease_until=UNIX_TIMESTAMP()+90 WHERE tenant_id=? AND id=?", j.State, j.fence, j.tid, j.ID)
	if e != nil {
		return j, e
	}
	return j, tx.Commit()
}
func (s *Service) advance(ctx context.Context, j work, next, reason, revision string, delay int) error {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	r, e := tx.ExecContext(ctx, `UPDATE wiki_space_builds SET state=?,reason=?,revision_id=?,fence='',lease_until=0,due_at=UNIX_TIMESTAMP()+?,updated_at=UNIX_TIMESTAMP()
 WHERE tenant_id=? AND id=? AND state=? AND fence=? AND lease_until>UNIX_TIMESTAMP()`, next, reason, revision, delay, j.tid, j.ID, j.State, j.fence)
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return nil
	}
	if next == "ready" || next == "rejected" || next == "failed" || next == "uncertain" {
		_, e = tx.ExecContext(ctx, "DELETE FROM wiki_space_build_outputs WHERE tenant_id=? AND job_id=?", j.tid, j.ID)
		if e != nil {
			return e
		}
	}
	return tx.Commit()
}
func (s *Service) check(ctx context.Context, j work) ([]wikispaces.Evidence, error) {
	if _, e := authorize(ctx, s.db, j.cid, j.space, false); e != nil {
		return nil, e
	}
	var one int
	e := s.db.QueryRowContext(ctx, "SELECT 1 FROM wiki_space_builds WHERE tenant_id=? AND id=? AND fence=? AND state=? AND lease_until>UNIX_TIMESTAMP()", j.tid, j.ID, j.fence, j.State).Scan(&one)
	if e != nil {
		return nil, e
	}
	return s.spaces.Resolve(ctx, j.cid, j.space, j.refs)
}
func (s *Service) renew(ctx context.Context, j work, cancel context.CancelFunc, done chan struct{}) {
	defer close(done)
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, e := authorize(ctx, s.db, j.cid, j.space, false); e != nil {
				cancel()
				return
			}
			r, e := s.db.ExecContext(ctx, "UPDATE wiki_space_builds SET lease_until=UNIX_TIMESTAMP()+90 WHERE tenant_id=? AND id=? AND fence=? AND lease_until>UNIX_TIMESTAMP()", j.tid, j.ID, j.fence)
			if e != nil {
				cancel()
				return
			}
			n, e := r.RowsAffected()
			if e != nil || n != 1 {
				cancel()
				return
			}
		}
	}
}

const waitState = "waiting_receipt"
const uncertainState = "unconfirmed_dispatch"

// A persisted provider result is usable only once its own authenticated tenant's ledger has settled.
func (s *Service) output(ctx context.Context, j work, stage string) (body, state string, err error) {
	key := billing.WikiCallKey(j.ID, stage)
	var result sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT c.state,o.body FROM billing_exposures e JOIN billing_inference_calls c ON c.tenant_id=e.tenant_id AND c.id=e.id
 LEFT JOIN wiki_space_build_outputs o ON o.tenant_id=e.tenant_id AND o.job_id=? AND o.stage=? AND o.call_id=c.id
 WHERE e.tenant_id=? AND e.idempotency_key=?`, j.ID, stage, j.tid, key).Scan(&state, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	switch state {
	case "settled":
		if result.Valid {
			return result.String, "done", nil
		}
		return "", uncertainState, nil
	case "voided", "voiding":
		return "", "provider_failed", nil
	case "review":
		return "", uncertainState, nil
	default:
		return "", waitState, nil
	}
}
func (s *Service) paid(ctx context.Context, j work, stage string, route Route, a article) (body, code string, err error) {
	body, code, err = s.output(ctx, j, stage)
	if err != nil || code != "" {
		return
	}
	if err = s.verifyRoute(ctx, stage, route); err != nil {
		return
	}
	request := billing.CompletionRequest{Model: route.Model, CredentialID: route.CredentialID, PriceVersion: route.PriceVersion, Prompt: j.Title}
	_, err = s.bill.CompleteWiki(ctx, s.vault, s.models(stage), request, j.ID, j.input.AssetID, stage, func(c context.Context) ([]llm.Message, error) {
		ev, e := s.check(c, j)
		if e != nil {
			return nil, e
		}
		return prompt(stage, j.Title, ev, a), nil
	}, func(c context.Context, tx *database.TenantTx, callID, raw string) error {
		// Settle even when the tenant has since closed the job. Only active jobs keep content.
		var state string
		row, e := tx.QueryRowContext(c, "SELECT state FROM wiki_space_builds WHERE tenant_id=? AND id=? FOR UPDATE", j.tid, j.ID)
		if e != nil {
			return e
		}
		e = row.Scan(&state)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		if state != j.State {
			return nil
		}
		if len(raw) > 8<<20 {
			raw = ""
		}
		_, e = tx.ExecContext(c, "INSERT INTO wiki_space_build_outputs(tenant_id,job_id,stage,call_id,body) VALUES(?,?,?,?,?)", j.tid, j.ID, stage, callID, raw)
		return e
	})
	if err != nil {
		if errors.Is(err, billing.ErrCallAlreadyClaimed) || errors.Is(err, billing.ErrInferenceAccounting) || errors.Is(err, billing.ErrAwaitingReview) {
			return s.output(ctx, j, stage)
		}
		return "", "", err
	}
	return s.output(ctx, j, stage)
}

func (s *Service) execute(ctx context.Context, j work) error {
	stage := "generate"
	route := j.input.Generate
	ev, e := s.check(ctx, j)
	if e != nil {
		return e
	}
	var a article
	if j.State != "generating" {
		body, code, e := s.output(ctx, j, "generate")
		if e != nil {
			return e
		}
		if code != "done" {
			return s.advance(ctx, j, "uncertain", uncertainState, "", 0)
		}
		a, e = parseArticle(body, ev)
		if e != nil {
			return e
		}
		stage = "review"
		route = j.input.Review
	}
	body, code, e := s.paid(ctx, j, stage, route, a)
	if e != nil {
		return e
	}
	switch code {
	case waitState, "":
		return s.advance(ctx, j, j.State, "", "", 5)
	case uncertainState:
		return s.advance(ctx, j, "uncertain", code, "", 0)
	case "provider_failed":
		return s.advance(ctx, j, "failed", code, "", 0)
	}
	ev, e = s.check(ctx, j)
	if e != nil {
		return e
	}
	if stage == "generate" {
		if _, e = parseArticle(body, ev); e != nil {
			return e
		}
		return s.advance(ctx, j, "reviewing", "", "", 0)
	}
	if e = s.recordReview(ctx, j, body, a); e != nil {
		return e
	}
	if j.State == "reviewing" {
		return s.advance(ctx, j, "saving", "", "", 0)
	}
	rev, e := s.spaces.Draft(ctx, j.cid, j.space, draft(j, a, ev))
	if e != nil {
		return e
	}
	return s.advance(ctx, j, "ready", "", rev.ID, 0)
}

func (s *Service) RunOne(ctx context.Context) (bool, error) {
	j, e := s.claim(ctx)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: j.tid, CommunityID: j.cid, ActorID: j.actor})
	workCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go s.renew(workCtx, j, cancel, done)
	e = s.execute(workCtx, j)
	cancel()
	<-done
	if e == nil {
		return true, nil
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	state, code, delay := "failed", "request_failed", 0
	switch {
	case errors.Is(e, errRejected):
		state, code = "rejected", "review_rejected"
	case errors.Is(e, errContent):
		code = "invalid_model_output"
	case errors.Is(e, ErrForbidden), errors.Is(e, wikispaces.ErrForbidden), errors.Is(e, billing.ErrBYOKNotFound):
		code = "authorization_changed"
	case errors.Is(e, wikispaces.ErrEvidence), errors.Is(e, wikispaces.ErrNotFound), errors.Is(e, ErrEvidence):
		code = "source_or_space_changed"
	case errors.Is(e, wikispaces.ErrInput), errors.Is(e, wikispaces.ErrConflict):
		code = "invalid_draft"
	case errors.Is(e, billing.ErrPriceChanged):
		code = "price_changed"
	case errors.Is(e, billing.ErrAIDisabled) || errors.Is(e, billing.ErrInsufficientBalance) || errors.Is(e, billing.ErrSubscriptionReadOnly):
		code = "billing_denied"
	case errors.Is(e, billing.ErrInferenceInput) || errors.Is(e, billing.ErrInferenceConfig) || errors.Is(e, billing.ErrInferenceProvider):
		code = "provider_failed"
	case errors.Is(e, billing.ErrInflightLimitExceeded):
		state, code, delay = j.State, "", 10
	case errors.Is(e, context.Canceled) || errors.Is(e, sql.ErrConnDone) || errors.Is(e, context.DeadlineExceeded):
		state, code, delay = j.State, "", 5
	default:
		// Retry database lock contention and other transient failures with the same paid call key.
		state, code, delay = j.State, "", 15
	}
	return true, s.advance(ctx, j, state, code, "", delay)
}

func (s *Service) Run(ctx context.Context, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	for ctx.Err() == nil {
		worked, e := s.RunOne(ctx)
		if ctx.Err() != nil {
			break
		}
		if e != nil {
			logger.Warn("空间 Wiki 构建暂缓")
		}
		if worked && e == nil {
			continue
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return nil
}
