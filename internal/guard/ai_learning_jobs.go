// Copyright 2026 Sakura-Bot
//
// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	guarddb "github.com/Sakura520222/Sakura-Bot/internal/db/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
)

// AILearningConcurrency limits concurrent extraction requests per process.
const AILearningConcurrency = 4

func (l *AILearning) dispatchLearningJobs(ctx context.Context, active map[string]bool, finished chan<- string, jobs *sync.WaitGroup) {
	if l.repo == nil || l.repo.DB == nil || len(active) >= AILearningConcurrency {
		return
	}
	due, err := l.repo.DueAILearningJobs(ctx, AILearningConcurrency)
	if err != nil {
		if ctx.Err() == nil {
			l.logger.Warn("查询 AI 风控学习队列失败", "error", err)
		}
		return
	}
	for _, job := range due {
		if ctx.Err() != nil || len(active) >= AILearningConcurrency {
			break
		}
		sampleID := rowStr(job, "sample_id")
		if active[sampleID] {
			continue
		}
		active[sampleID] = true
		jobs.Go(func() {
			defer func() { finished <- sampleID }()
			l.runSingleLearningJob(ctx, job)
		})
	}
}

func (l *AILearning) runSingleLearningJob(ctx context.Context, rawJob guarddb.Row) {
	sampleID, token := rowStr(rawJob, "sample_id"), rowStr(rawJob, "token")
	userID, chatID := rowInt64(rawJob, "user_id"), rowInt64(rawJob, "chat_id")
	if sampleID == "" || userID == 0 {
		return
	}

	var claimed guarddb.Row
	var samples []guarddb.Row
	var skipReason string
	cfg := l.getCfg().AILearning
	err := l.repo.WithLock(ctx, userID, func(st *guarddb.Store) error {
		job, err := st.ClaimAILearningJob(ctx, sampleID, token, guarddb.AILearningLeaseDuration)
		if err != nil || job == nil {
			return err
		}
		claimed = job
		if !l.Enabled(chatID) {
			skipReason = "learning_disabled"
			return nil
		}
		sample, err := st.GetAISample(ctx, sampleID)
		if err != nil {
			return err
		}
		if !eligibleLearningSample(sample) {
			skipReason = "sample_ineligible"
			return nil
		}
		history, err := st.SimilarAISamples(ctx, chatID, time.Now().UTC(), cfg.AnalysisWindowDays, cfg.HistorySampleLimit)
		if err != nil {
			return err
		}
		samples = []guarddb.Row{sample}
		for _, prior := range history {
			if rowStr(prior, "id") != sampleID {
				samples = append(samples, prior)
			}
		}
		return nil
	})
	if claimed == nil {
		if err != nil && ctx.Err() == nil {
			l.logger.Warn("认领 AI 风控学习任务失败", "sample_id", sampleID, "error", err)
		}
		return
	}
	token = rowStr(claimed, "token")
	defer func() {
		if ctx.Err() == nil {
			return
		}
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = l.repo.Reader(releaseCtx, func(st *guarddb.Store) error {
			return st.RetryAILearningJobLater(releaseCtx, sampleID, token, 0, "worker_interrupted")
		})
	}()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		l.recordLearningFailure(ctx, claimed, learningFailure{code: "storage_failed"})
		return
	}
	if skipReason != "" {
		err := l.repo.Reader(ctx, func(st *guarddb.Store) error {
			_, err := st.SaveAILearningJob(ctx, sampleID, token, "skipped", nil, 0, &skipReason)
			return err
		})
		if err != nil && ctx.Err() == nil {
			l.logger.Warn("保存 AI 风控学习跳过状态失败", "sample_id", sampleID, "error", err)
		}
		return
	}

	jobCtx, cancel := context.WithCancel(ctx)
	leaseDone := make(chan struct{})
	go func() {
		defer close(leaseDone)
		l.keepLearningLease(jobCtx, sampleID, token, cancel)
	}()
	defer func() {
		cancel()
		<-leaseDone
	}()

	rules, failure := l.extractLearningRules(jobCtx, chatID, cfg.Targets, samples)
	if jobCtx.Err() != nil {
		return
	}
	if failure.code != "" {
		l.recordLearningFailure(jobCtx, claimed, failure)
		return
	}
	if err := l.applyLearningRules(jobCtx, sampleID, token, userID, chatID, rules); err != nil && jobCtx.Err() == nil {
		l.logger.Warn("保存 AI 风控学习结果失败", "sample_id", sampleID, "error", err)
		l.recordLearningFailure(jobCtx, claimed, learningFailure{code: "storage_failed"})
	}
}

func eligibleLearningSample(row guarddb.Row) bool {
	return rowStr(row, "label") == "positive" && rowStr(row, "status") != "invalid" && rowStr(row, "status") != "skipped"
}

func (l *AILearning) keepLearningLease(ctx context.Context, sampleID, token string, cancel context.CancelFunc) {
	ticker := time.NewTicker(guarddb.AILearningLeaseDuration / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var renewed bool
			err := l.repo.Reader(ctx, func(st *guarddb.Store) error {
				var err error
				renewed, err = st.RenewAILearningJobLease(ctx, sampleID, token)
				return err
			})
			if err != nil && ctx.Err() == nil {
				l.logger.Warn("续租 AI 风控学习任务失败", "sample_id", sampleID, "error", err)
			}
			if !renewed {
				cancel()
				return
			}
		}
	}
}

type learningFailure struct {
	code       string
	httpStatus int
	manual     bool
}

func classifyLearningResponse(response *llm.CompleteResponse, err error) learningFailure {
	if err != nil {
		var apiErr *llm.APIError
		var streamErr *llm.IncompleteStreamError
		var netErr net.Error
		switch {
		case errors.As(err, &apiErr):
			failure := learningFailure{httpStatus: apiErr.StatusCode}
			switch apiErr.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden:
				failure.code, failure.manual = "model_auth_failed", true
			case http.StatusNotFound:
				failure.code, failure.manual = "model_not_found", true
			case http.StatusTooManyRequests:
				failure.code = "model_rate_limited"
			case http.StatusRequestTimeout, http.StatusGatewayTimeout:
				failure.code = "model_timeout"
			default:
				if apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
					failure.code, failure.manual = "model_request_rejected", true
				} else {
					failure.code = "model_unavailable"
				}
			}
			return failure
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.As(err, &netErr) && netErr.Timeout():
			return learningFailure{code: "model_timeout"}
		case errors.As(err, &streamErr):
			return learningFailure{code: "model_incomplete"}
		default:
			return learningFailure{code: "model_unavailable"}
		}
	}

	switch {
	case response == nil:
		return learningFailure{code: "model_empty_response"}
	case response.FinishReason == "length":
		return learningFailure{code: "model_output_truncated", manual: true}
	case response.FinishReason == "content_filter":
		return learningFailure{code: "model_content_filtered", manual: true}
	case response.FinishReason != "stop":
		return learningFailure{code: "model_incomplete"}
	case strings.TrimSpace(response.Content) == "":
		return learningFailure{code: "model_empty_response"}
	default:
		return learningFailure{}
	}
}

func (l *AILearning) recordLearningFailure(ctx context.Context, job guarddb.Row, failure learningFailure) {
	sampleID, token := rowStr(job, "sample_id"), rowStr(job, "token")
	payload := map[string]any{}
	if failure.httpStatus != 0 {
		payload["http_status"] = failure.httpStatus
	}
	var saved bool
	var state string
	err := l.repo.Reader(ctx, func(st *guarddb.Store) error {
		var err error
		if failure.manual {
			state = "manual"
			saved, err = st.SaveAILearningJob(ctx, sampleID, token, state, payload, 0, &failure.code)
		} else {
			state, saved, err = st.FailOrRetryAILearningJob(ctx, job, payload, 0, failure.code)
		}
		return err
	})
	if err != nil && ctx.Err() == nil {
		l.logger.Warn("保存 AI 风控学习失败状态失败", "sample_id", sampleID, "error", err)
	}
	if saved {
		l.logger.Warn("AI 风控学习任务失败", "sample_id", sampleID, "reason", failure.code,
			"http_status", failure.httpStatus, "attempts", rowInt64(job, "attempts"), "state", state)
	}
}

func (l *AILearning) extractLearningRules(ctx context.Context, chatID int64, targets []string, samples []guarddb.Row) ([]guarddb.AIRuleUpsert, learningFailure) {
	if l.completer == nil {
		return nil, learningFailure{code: "model_unconfigured", manual: true}
	}
	validIDs := make(map[string]bool, len(samples))
	summaries := make([]map[string]any, 0, len(samples))
	for _, sample := range samples {
		id := rowStr(sample, "id")
		validIDs[id] = true
		summaries = append(summaries, map[string]any{
			"id": id, "label": rowStr(sample, "label"), "payload": rowPayload(sample),
		})
	}
	prompt, err := json.Marshal(map[string]any{"chat_id": chatID, "targets": targets, "samples": summaries})
	if err != nil {
		return nil, learningFailure{code: "sample_encoding_failed", manual: true}
	}
	// The purpose client resolves the active model together with its endpoint and credentials.
	response, err := l.completer.CompleteChat(ctx, llm.CompleteRequest{
		Temperature:    llm.Float64(0),
		ResponseFormat: &llm.ResponseFormat{Type: "json_object"},
		Messages: []llm.Message{
			{Role: "system", Content: llm.Str(`你是社群风控规则提取器。根据违规样本归纳高准度的特征规则，最多返回 10 条。证据必须来自提供的样本，证据不足时返回 {"rules":[]}。只输出完整 JSON：{"rules":[{"rule_type":"message|link|nickname|username|pattern","match_kind":"keyword|domain|regex","value":"...","confidence":0.9,"explanation":"...","evidence_sample_ids":["..."]}]}`)},
			{Role: "user", Content: llm.Str(string(prompt))},
		},
	})
	if failure := classifyLearningResponse(response, err); failure.code != "" {
		return nil, failure
	}
	var parsed struct {
		Rules []CandidateRule `json:"rules"`
	}
	if err := json.Unmarshal([]byte(extractJSONObject(response.Content)), &parsed); err != nil || parsed.Rules == nil {
		return nil, learningFailure{code: "invalid_json"}
	}

	candidates := SanitizeCandidateRules(parsed.Rules, validIDs)
	rules := make([]guarddb.AIRuleUpsert, 0, len(candidates))
	actor := "system:ai_learning"
	for _, candidate := range candidates {
		normalized := candidate.Value
		if candidate.MatchKind == "keyword" {
			normalized = NormalizeText(normalized)
		}
		rules = append(rules, guarddb.AIRuleUpsert{
			RuleKey:         guarddb.RuleKey(chatID, candidate.RuleType, candidate.MatchKind, normalized),
			ChatID:          chatID,
			RuleType:        candidate.RuleType,
			MatchKind:       candidate.MatchKind,
			Value:           candidate.Value,
			NormalizedValue: normalized,
			Confidence:      candidate.Confidence,
			Model:           &response.Model,
			Actor:           &actor,
			Explanation:     candidate.Explanation,
			SampleIDs:       candidate.EvidenceSampleIDs,
		})
	}
	// Apply shared rules in a stable locking order across workers.
	slices.SortStableFunc(rules, func(a, b guarddb.AIRuleUpsert) int { return strings.Compare(a.RuleKey, b.RuleKey) })
	return rules, learningFailure{}
}

func (l *AILearning) applyLearningRules(ctx context.Context, sampleID, token string, userID, chatID int64, rules []guarddb.AIRuleUpsert) error {
	var finished bool
	var extracted int
	err := l.repo.WithLock(ctx, userID, func(st *guarddb.Store) error {
		return st.Atomic(ctx, func(tx *guarddb.Store) error {
			owned, err := tx.LockAILearningJob(ctx, sampleID, token)
			if err != nil || !owned {
				return err
			}
			sample, err := tx.GetAISample(ctx, sampleID)
			if err != nil {
				return err
			}
			var skipReason string
			switch {
			case !l.Enabled(chatID):
				skipReason = "learning_disabled"
			case !eligibleLearningSample(sample):
				skipReason = "sample_ineligible"
			}
			if skipReason != "" {
				_, err := tx.SaveAILearningJob(ctx, sampleID, token, "skipped", nil, 0, &skipReason)
				return err
			}

			cfg := l.getCfg().AILearning
			previousKey := ""
			for _, rule := range rules {
				saved, err := saveLearningRule(ctx, tx, cfg, rule)
				if err != nil {
					return err
				}
				if saved && rule.RuleKey != previousKey {
					extracted++
					previousKey = rule.RuleKey
				}
			}
			learned := "learned"
			if err := tx.SaveAISample(ctx, sample, guarddb.AISampleUpdate{Status: &learned, ClearErr: true}); err != nil {
				return err
			}
			finished, err = tx.SaveAILearningJob(ctx, sampleID, token, "done", map[string]any{"extracted": extracted}, 0, nil)
			if err == nil && !finished {
				return errors.New("AI 风控学习任务已失去租约")
			}
			return err
		})
	})
	if err == nil && finished {
		l.logger.Info("AI 风控学习任务已完成", "sample_id", sampleID, "extracted", extracted)
	}
	return err
}

func saveLearningRule(ctx context.Context, st *guarddb.Store, cfg AILearningSettings, rule guarddb.AIRuleUpsert) (bool, error) {
	// An administrator may have corrected or removed evidence while the model was running.
	evidence, err := st.AISamplesByIDs(ctx, rule.SampleIDs)
	if err != nil {
		return false, err
	}
	rule.SampleIDs = make([]string, 0, len(evidence))
	for _, row := range evidence {
		if rowStr(row, "label") != "negative" && rowStr(row, "status") != "invalid" {
			rule.SampleIDs = append(rule.SampleIDs, rowStr(row, "id"))
		}
	}
	if len(rule.SampleIDs) == 0 {
		return false, nil
	}
	rule.Action = cfg.DefaultAction
	upserted, err := st.UpsertAIRule(ctx, rule)
	if err != nil {
		return false, err
	}
	id := rowStr(upserted, "id")
	linked, err := st.AISamplesByIDs(ctx, parseAnyStringSlice(upserted["sample_ids"]))
	if err != nil {
		return false, err
	}
	if err := st.RefreshAIRuleStats(ctx, id, linked); err != nil {
		return false, err
	}
	if cfg.Activation != "auto" || rowStr(upserted, "status") != "candidate" || rule.Confidence < cfg.MinConfidence {
		return true, nil
	}
	current, err := st.GetAIRuleLocked(ctx, id)
	if err != nil {
		return false, err
	}
	if rowInt64(current, "positives") >= int64(cfg.MinPositiveSamples) &&
		rowInt64(current, "reporters") >= int64(cfg.MinReporters) &&
		rowInt64(current, "target_users") >= int64(cfg.MinTargetUsers) {
		return true, st.SetAIRuleStatus(ctx, current, "active", guarddb.AIRuleStatusOptions{
			Actor: "system:auto_activate", Activate: true, ExpiresDays: cfg.RuleExpiryDays,
		})
	}
	return true, nil
}
