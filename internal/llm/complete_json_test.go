// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package llm

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestCompleteChatJSONRequiresCompletedChoice(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire chatRequestWire
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil || wire.Stream || wire.StreamOptions != nil ||
			wire.Model != "fixture-model" || r.Header.Get("Accept") != "application/json" {
			t.Errorf("unexpected completion request: %+v, %v", wire, err)
		}
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, `{"choices":[{"index":1,"message":{"content":"other"},"finish_reason":"stop"},{"index":0,"message":{"content":"complete"},"finish_reason":"stop"}],"usage":{"prompt_tokens":13,"completion_tokens":7}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"content":"partial"}}]}`)
	}))
	t.Cleanup(upstream.Close)
	client := NewClient(AIConfigFunc(func() AIConfig {
		return AIConfig{BaseURL: upstream.URL, Model: "fixture-model"}
	}))
	req := CompleteRequest{NonStreaming: true, Messages: []Message{{Role: "user", Content: Str("fixture")}}}
	got, err := client.CompleteChat(t.Context(), req)
	if err != nil || got == nil || got.Content != "complete" || got.FinishReason != "stop" ||
		got.Usage.PromptTokens != 13 || got.Usage.CompletionTokens != 7 {
		t.Fatalf("unexpected completion: %+v %v", got, err)
	}
	if got, err := client.CompleteChat(t.Context(), req); got != nil || !errors.Is(err, ErrIncompleteCompletion) {
		t.Fatalf("accepted unfinished JSON: %+v %v", got, err)
	}
}
