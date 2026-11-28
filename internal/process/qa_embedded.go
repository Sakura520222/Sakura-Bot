// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package process

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
)

type embeddedQARun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// NewEmbeddedQAManager starts the same assistant under the main process's
// context. No process signals are sent when stopping it.
func NewEmbeddedQAManager(parent context.Context, cfg QAConfigSource, logger *slog.Logger, run func(context.Context) error) *QAManager {
	m := NewQAManager(cfg, "", logger)
	m.parent, m.embedded = parent, run
	return m
}

func (m *QAManager) startEmbeddedLocked() QAActionResult {
	if m.parent.Err() != nil {
		return QAActionResult{Message: i18n.T("qabot.not_running_short", nil)}
	}
	ctx, cancel := context.WithCancel(m.parent)
	instance := &embeddedQARun{cancel: cancel, done: make(chan struct{})}
	m.active = instance
	m.startedAt = time.Now()
	go func() {
		defer func() {
			if failure := recover(); failure != nil {
				m.logger.Error("进程内助手异常退出", "panic_type", fmt.Sprintf("%T", failure))
			}
			cancel()
			m.mu.Lock()
			m.active = nil
			m.startedAt = time.Time{}
			close(instance.done)
			m.mu.Unlock()
		}()
		if err := m.embedded(ctx); err != nil && ctx.Err() == nil {
			m.logger.Warn("进程内助手退出", "error_type", fmt.Sprintf("%T", err))
		}
	}()
	pid := os.Getpid()
	return QAActionResult{Success: true, PID: &pid, Message: i18n.T("qabot.started", map[string]string{"pid": strconv.Itoa(pid)})}
}

func (m *QAManager) stopEmbedded(timeout time.Duration) QAActionResult {
	m.mu.Lock()
	instance := m.active
	m.mu.Unlock()
	if instance == nil {
		return QAActionResult{Success: true, Message: i18n.T("qabot.not_running_short", nil)}
	}
	instance.cancel()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-instance.done:
		return QAActionResult{Success: true, Message: i18n.T("qabot.stopped", map[string]string{"pid": strconv.Itoa(os.Getpid())})}
	case <-timer.C:
		return QAActionResult{Message: "等待助手停止超时"}
	}
}
