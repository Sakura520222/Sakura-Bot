// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package wiki

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
)

func TestAlbumWindowAccountsForCompletedSiblings(t *testing.T) {
	ctx := t.Context()
	failed := errors.New("fixture failure")
	siblingStarted := make(chan struct{})
	completed, prefix, err := runAlbumBatch(ctx, []string{"failed", "succeeded"}, 2, func(got context.Context, group string) error {
		if got != ctx {
			t.Error("active album received a context canceled by sibling failures")
		}
		if group == "failed" {
			<-siblingStarted
			return failed
		}
		close(siblingStarted)
		return nil
	})
	if completed != 1 || prefix != 0 || !errors.Is(err, failed) {
		t.Fatalf("unexpected partial album progress: completed %d prefix %d error %v", completed, prefix, err)
	}
	completed, prefix, err = runAlbumBatch(ctx, []string{"saved", "failed", "later"}, 1, func(_ context.Context, group string) error {
		switch group {
		case "failed":
			return failed
		case "later":
			t.Error("a later album was admitted after the first error")
		}
		return nil
	})
	if completed != 1 || prefix != 1 || !errors.Is(err, failed) {
		t.Fatalf("unexpected album checkpoint: completed %d prefix %d error %v", completed, prefix, err)
	}
}

func TestWikiAlbumRetriesIncompleteStreamWithJSON(t *testing.T) {
	store := isolatedWikiStore(t)
	ctx := t.Context()
	if err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	ch, err := store.RegisterChannel(ctx, ChannelEntity{ID: 900004, Title: "Album", Username: "wiki_album_test", Broadcast: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultWikiConfig()
	cfg.Enabled = true
	if err := store.ConfigureChannel(ctx, ch.ID, cfg, "integration"); err != nil {
		t.Fatal(err)
	}
	id, err := store.EnqueueJob(ctx, nil, ch.ID, "update", "integration", "", false)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.ClaimJob(ctx)
	if err != nil || job == nil || job.ID != id {
		t.Fatalf("could not claim fixture job: %+v %v", job, err)
	}
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "bad fixture", http.StatusBadRequest)
			return
		}
		attempt := calls.Add(1)
		if attempt == 1 && body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}],\"usage\":{\"prompt_tokens\":13,\"completion_tokens\":3}}\n\n")
			return
		}
		if attempt != 2 || body.Stream {
			t.Errorf("unexpected transport at attempt %d: stream %t", attempt, body.Stream)
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"complete"},"finish_reason":"stop"}],"usage":{"prompt_tokens":17,"completion_tokens":5}}`)
	}))
	t.Cleanup(upstream.Close)
	engine := NewEngine(store, nil, nil)
	route := LLMRoute{Caller: &configLLMCaller{aiCfg: llm.AIConfig{BaseURL: upstream.URL, Model: "fixture-model"}}, Model: "fixture-model"}
	text, err := engine.requestAlbum(ctx, job, cfg, route, "fixture", "album", "整理 Telegram 图文", 1)
	if err != nil || text != "complete" || calls.Load() != 2 {
		t.Fatalf("failed to recover the current album: %q, %v, calls %d", text, err, calls.Load())
	}
	var raw []byte
	if err := store.DB.QueryRowContext(ctx, "SELECT progress FROM wiki_jobs WHERE id=?", id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	progress := decodeMapJSON(raw)
	if mapInt(progress, "input_tokens") != 30 || mapInt(progress, "output_tokens") != 8 ||
		mapInt(progress, "reserved_tokens") != 0 || mapString(progress, "stage") != "albums" {
		t.Fatalf("checkpoint didn't account for both attempts: %+v", progress)
	}
}
