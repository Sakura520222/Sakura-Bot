// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/process"
	"github.com/Sakura520222/Sakura-Bot/internal/scheduler"
	"github.com/Sakura520222/Sakura-Bot/internal/submission"
)

func TestAssistantHealthCheckRequiresLocalProcessManager(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(filepath.Join(dir, ".env"), filepath.Join(dir, "config.json"))
	logger := slog.Default()
	for _, tt := range []struct {
		name      string
		assistant *process.QAManager
		want      bool
	}{
		{name: "external"},
		{name: "local", assistant: process.NewQAManager(cfg, dir, logger), want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tasks := scheduler.New(time.UTC, logger)
			registerJobs(tasks, cfg, nil, nil, nil, &submission.RequestService{}, &submission.ReviewService{}, tt.assistant, logger)
			registered := false
			for _, job := range tasks.Jobs() {
				registered = registered || job.ID == "qa_bot_health_check"
			}
			if registered != tt.want {
				t.Fatalf("assistant health task registered = %t, want %t", registered, tt.want)
			}
		})
	}
}
