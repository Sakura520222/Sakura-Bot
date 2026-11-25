// Copyright 2026 Sakura-Bot
//
// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	guarddb "github.com/Sakura520222/Sakura-Bot/internal/db/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
)

type learningCompleterFunc func(context.Context, llm.CompleteRequest) (*llm.CompleteResponse, error)

func (f learningCompleterFunc) CompleteChat(ctx context.Context, req llm.CompleteRequest) (*llm.CompleteResponse, error) {
	return f(ctx, req)
}

func TestLearningExtractorUsesConfiguredModel(t *testing.T) {
	var selectedModel atomic.Value
	selectedModel.Store("guard-production")
	clientServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request llm.CompleteRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		model := selectedModel.Load().(string)
		if request.Model != model {
			t.Errorf("model = %q, want %q", request.Model, model)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if request.ResponseFormat == nil || request.ResponseFormat.Type != "json_object" {
			t.Error("expected structured output")
		}
		chunk, _ := json.Marshal(map[string]any{
			"model": model,
			"choices": []map[string]any{{
				"index": 0, "finish_reason": "stop",
				"delta": map[string]string{"content": learningRulesJSON("sample")},
			}},
		})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	defer clientServer.Close()

	client := llm.NewClient(llm.AIConfigFunc(func() llm.AIConfig {
		return llm.AIConfig{BaseURL: clientServer.URL, Model: selectedModel.Load().(string)}
	}))
	learning := NewAILearning(nil, nil, DefaultGuardConfig, client, nil)
	for _, model := range []string{"guard-production", "guard-reloaded"} {
		selectedModel.Store(model)
		rules, failure := learning.extractLearningRules(t.Context(), -1001, []string{"message"}, []guarddb.Row{
			{"id": "sample", "label": "positive"},
		})
		if failure.code != "" || len(rules) != 1 || *rules[0].Model != model {
			t.Fatalf("rules = %+v, failure = %+v, model = %q", rules, failure, model)
		}
	}
}

func TestLearningFailureClassification(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		response *llm.CompleteResponse
		code     string
		manual   bool
	}{
		{name: "authentication", err: &llm.APIError{StatusCode: 401}, code: "model_auth_failed", manual: true},
		{name: "missing model", err: &llm.APIError{StatusCode: 404}, code: "model_not_found", manual: true},
		{name: "invalid parameter", err: &llm.APIError{StatusCode: 422}, code: "model_request_rejected", manual: true},
		{name: "rate limit", err: &llm.APIError{StatusCode: 429}, code: "model_rate_limited"},
		{name: "unavailable", err: &llm.APIError{StatusCode: 503}, code: "model_unavailable"},
		{name: "timeout", err: context.DeadlineExceeded, code: "model_timeout"},
		{name: "interrupted", err: &llm.IncompleteStreamError{Cause: io.ErrUnexpectedEOF}, code: "model_incomplete"},
		{name: "truncated", response: &llm.CompleteResponse{FinishReason: "length"}, code: "model_output_truncated", manual: true},
		{name: "filtered", response: &llm.CompleteResponse{FinishReason: "content_filter"}, code: "model_content_filtered", manual: true},
		{name: "empty", response: &llm.CompleteResponse{FinishReason: "stop"}, code: "model_empty_response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyLearningResponse(tc.response, tc.err); got.code != tc.code || got.manual != tc.manual {
				t.Fatalf("classification = %+v, want %s manual=%t", got, tc.code, tc.manual)
			}
		})
	}
}

func TestLearningExtractorRequiresRuleArray(t *testing.T) {
	for _, tc := range []struct {
		content string
		want    string
	}{
		{content: `{"rules":[]}`},
		{content: `{"rules":null}`, want: "invalid_json"},
		{content: `{"other":[]}`, want: "invalid_json"},
		{content: `{"rules":[}`, want: "invalid_json"},
	} {
		t.Run(tc.content, func(t *testing.T) {
			client := learningCompleterFunc(func(context.Context, llm.CompleteRequest) (*llm.CompleteResponse, error) {
				return &llm.CompleteResponse{FinishReason: "stop", Content: tc.content}, nil
			})
			learning := NewAILearning(nil, nil, DefaultGuardConfig, client, nil)
			rules, failure := learning.extractLearningRules(t.Context(), -1001, nil, nil)
			if len(rules) != 0 || failure.code != tc.want {
				t.Fatalf("rules = %+v, failure = %+v, want %q", rules, failure, tc.want)
			}
		})
	}
}

const learningTestChat int64 = -1001110001

func learningTestConfig() GuardConfig {
	cfg := DefaultGuardConfig()
	cfg.AILearning.Enabled = true
	group := DefaultGuardGroup()
	group.Enabled = true
	group.AILearningEnabled = true
	cfg.Groups["-1001110001"] = group
	return cfg
}

func learningRulesJSON(sampleID string) string {
	return fmt.Sprintf(`{"rules":[{"rule_type":"message","match_kind":"keyword","value":"spam template","confidence":0.95,"evidence_sample_ids":[%q]}]}`, sampleID)
}

func enqueueLearningTestSample(t *testing.T, repo *guarddb.Repository, userID int64) string {
	t.Helper()
	id := newUUIDHex()
	err := repo.WithLock(t.Context(), userID, func(st *guarddb.Store) error {
		_, _, err := st.CreateAISample(t.Context(), guarddb.AISampleInsert{
			ID: id, IdempotencyKey: sha256Hex(id), ChatID: learningTestChat, UserID: userID,
			Source: "admin_report", Label: "positive", Status: "queued",
			Payload: map[string]any{"text": "synthetic sample"},
		})
		if err != nil {
			return err
		}
		return st.EnqueueAILearningJob(t.Context(), id, learningTestChat, userID)
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func learningTestJob(t *testing.T, repo *guarddb.Repository, sampleID string) guarddb.Row {
	t.Helper()
	var job guarddb.Row
	err := repo.Reader(t.Context(), func(st *guarddb.Store) error {
		var err error
		job, err = st.GetAILearningJob(t.Context(), sampleID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestMySQLLearningJobsRunConcurrentlyAndMergeEvidence(t *testing.T) {
	repo := isolatedGuardRepository(t)
	const total = AILearningConcurrency + 2
	started := make(chan string, total)
	release := make(map[string]chan struct{}, total)
	var sampleIDs []string
	for i := range total {
		id := enqueueLearningTestSample(t, repo, int64(i+1))
		sampleIDs = append(sampleIDs, id)
		release[id] = make(chan struct{})
	}
	var running, peak atomic.Int64
	client := learningCompleterFunc(func(ctx context.Context, req llm.CompleteRequest) (*llm.CompleteResponse, error) {
		var prompt struct {
			Samples []struct{ ID string } `json:"samples"`
		}
		if err := json.Unmarshal([]byte(*req.Messages[1].Content), &prompt); err != nil {
			return nil, err
		}
		id := prompt.Samples[0].ID
		n := running.Add(1)
		defer running.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		started <- id
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release[id]:
			return &llm.CompleteResponse{Model: "guard-production", FinishReason: "stop", Content: learningRulesJSON(id)}, nil
		}
	})
	learning := NewAILearning(repo, nil, learningTestConfig, client, nil)
	learning.Start(t.Context())
	defer learning.Stop()

	nextStarted := func() string {
		t.Helper()
		select {
		case id := <-started:
			return id
		case <-time.After(3 * time.Second):
			t.Fatal("next job did not start within a free worker slot")
			return ""
		}
	}
	var inFlight []string
	for range AILearningConcurrency {
		inFlight = append(inFlight, nextStarted())
	}
	close(release[inFlight[len(inFlight)-1]])
	// The free slot must refill before the remaining first wave finishes or the poll ticker fires.
	next := nextStarted()
	if slices.Contains(inFlight, next) {
		t.Fatalf("job started twice: %s", next)
	}
	for id, gate := range release {
		if id != inFlight[len(inFlight)-1] {
			close(gate)
		}
	}

	deadline := time.Now().Add(8 * time.Second)
	for {
		page, err := repo.ListAILearningJobs(t.Context(), nil, "", 20, 0)
		if err != nil {
			t.Fatal(err)
		}
		if page.Counts["done"] == total {
			for _, job := range page.Rows {
				if rowInt64(job, "attempts") != 1 || rowInt64(rowPayload(job), "extracted") != 1 {
					t.Fatalf("unexpected job result: %v", job)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("jobs did not finish: %v", page.Counts)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if peak.Load() != AILearningConcurrency {
		t.Errorf("peak concurrency = %d, want %d", peak.Load(), AILearningConcurrency)
	}
	rules, err := repo.ListAIRules(t.Context(), nil, "", "", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules.Rows) != 1 {
		t.Fatalf("got %d rules, want a single merged rule", len(rules.Rows))
	}
	rule := rules.Rows[0]
	gotIDs := parseAnyStringSlice(rule["sample_ids"])
	slices.Sort(gotIDs)
	slices.Sort(sampleIDs)
	if !slices.Equal(gotIDs, sampleIDs) || rowInt64(rule, "positives") != total || rowStr(rule, "status") != "candidate" {
		t.Fatalf("rule lost evidence or changed the activation policy: %v", rule)
	}
}

func TestMySQLLearningLeaseFencesStaleResults(t *testing.T) {
	ctx := t.Context()
	repo := isolatedGuardRepository(t)
	const userID = 321
	id := enqueueLearningTestSample(t, repo, userID)
	job := learningTestJob(t, repo, id)
	var expiredToken, currentToken string
	err := repo.WithLock(ctx, userID, func(st *guarddb.Store) error {
		claim, err := st.ClaimAILearningJob(ctx, id, rowStr(job, "token"), guarddb.AILearningLeaseDuration)
		if err != nil {
			return err
		}
		expiredToken = rowStr(claim, "token")
		if ok, err := st.RenewAILearningJobLease(ctx, id, expiredToken); err != nil || !ok {
			return fmt.Errorf("renewed = %t, error = %v", ok, err)
		}
		if _, err := st.Exec(ctx, "UPDATE moderation_ai_learning_jobs SET retry_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE sample_id=?", id); err != nil {
			return err
		}
		claim, err = st.ClaimAILearningJob(ctx, id, expiredToken, guarddb.AILearningLeaseDuration)
		currentToken = rowStr(claim, "token")
		return err
	})
	if err != nil || expiredToken == "" || currentToken == "" || currentToken == expiredToken {
		t.Fatalf("claim replacement failed: %v", err)
	}
	learning := NewAILearning(repo, nil, learningTestConfig, nil, nil)
	rule := guarddb.AIRuleUpsert{
		ChatID: learningTestChat, RuleType: "message", MatchKind: "keyword", SampleIDs: []string{id},
		RuleKey: guarddb.RuleKey(learningTestChat, "message", "keyword", "spam template"),
		Value:   "spam template", NormalizedValue: "spam template", Confidence: 0.9,
	}
	if err := learning.applyLearningRules(ctx, id, expiredToken, userID, learningTestChat, []guarddb.AIRuleUpsert{rule}); err != nil {
		t.Fatal(err)
	}
	if job := learningTestJob(t, repo, id); rowStr(job, "status") != "running" || rowStr(job, "token") != currentToken {
		t.Fatalf("stale worker changed the active job: %v", job)
	}
	if ok, err := learning.ReviewSample(ctx, id, "correct", "test"); !ok || err != nil {
		t.Fatalf("correct sample: %t %v", ok, err)
	}
	if err := learning.applyLearningRules(ctx, id, currentToken, userID, learningTestChat, []guarddb.AIRuleUpsert{rule}); err != nil {
		t.Fatal(err)
	}
	if job := learningTestJob(t, repo, id); rowStr(job, "status") != "skipped" || rowStr(job, "error") != "sample_ineligible" {
		t.Fatalf("corrected sample should stop learning: %v", job)
	}
	rules, err := repo.ListAIRules(ctx, nil, "", "", 10, 0)
	if err != nil || len(rules.Rows) != 0 {
		t.Fatalf("stale or corrected result created a rule: %v, %v", rules, err)
	}
	if ok, err := learning.ReviewSample(ctx, id, "confirm", "test"); !ok || err != nil {
		t.Fatalf("confirm sample: %t %v", ok, err)
	}
	if job := learningTestJob(t, repo, id); rowStr(job, "status") != "queued" || rowInt64(job, "attempts") != 0 {
		t.Fatalf("reconfirmed sample should be queued: %v", job)
	}
}

func TestMySQLLearningFailuresChooseRetryOrManual(t *testing.T) {
	repo := isolatedGuardRepository(t)
	for _, tc := range []struct {
		code          int
		state, reason string
		backoff       time.Duration
	}{
		{code: 401, state: "manual", reason: "model_auth_failed"},
		{code: 503, state: "queued", reason: "model_unavailable", backoff: 30 * time.Second},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			id := enqueueLearningTestSample(t, repo, int64(tc.code))
			client := learningCompleterFunc(func(context.Context, llm.CompleteRequest) (*llm.CompleteResponse, error) {
				return nil, &llm.APIError{StatusCode: tc.code, Body: "private upstream body"}
			})
			learning := NewAILearning(repo, nil, learningTestConfig, client, nil)
			learning.runSingleLearningJob(t.Context(), learningTestJob(t, repo, id))
			job := learningTestJob(t, repo, id)
			if rowStr(job, "status") != tc.state || rowStr(job, "error") != tc.reason || rowInt64(job, "attempts") != 1 ||
				rowInt64(rowPayload(job), "http_status") != int64(tc.code) || strings.Contains(fmt.Sprint(job), "private upstream body") {
				t.Fatalf("unexpected failure state: %v", job)
			}
			retry, retryOK := job["retry_at"].(time.Time)
			updated, updatedOK := job["updated_at"].(time.Time)
			if !retryOK || !updatedOK || retry.Sub(updated) != tc.backoff {
				t.Fatalf("retry = %v, updated = %v, expected delay %s", job["retry_at"], job["updated_at"], tc.backoff)
			}
		})
	}
}
