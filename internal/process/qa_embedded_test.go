// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package process

import (
	"context"
	"os"
	"testing"
	"time"
)

type embeddedQAConfig struct{}

func (embeddedQAConfig) QABotEnabled() bool              { return true }
func (embeddedQAConfig) QABotToken() string              { return "12345:fixture" }
func (embeddedQAConfig) LookupEnv(string) (string, bool) { return "", false }
func (embeddedQAConfig) ConfiguredQARuntime() string     { return "go" }
func (embeddedQAConfig) SaveQARuntime(string) error      { return nil }

func TestEmbeddedQAWaitsForShutdownBeforeRestart(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	manager := NewEmbeddedQAManager(parent, embeddedQAConfig{}, nil, func(ctx context.Context) error {
		started <- struct{}{}
		<-ctx.Done()
		<-release
		return nil
	})
	result := manager.Start()
	if !result.Success || result.PID == nil || *result.PID != os.Getpid() {
		t.Fatalf("embedded start: %+v", result)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("assistant did not start")
	}
	if manager.Stop(time.Millisecond).Success || manager.Start().Success {
		t.Fatal("stopping assistant allowed a second receiver")
	}
	close(release)
	if result := manager.Restart(); !result.Success || !manager.Status().Running {
		t.Fatalf("embedded restart: %+v", result)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("assistant did not restart")
	}
	cancel()
	if result := manager.Stop(time.Second); !result.Success || manager.Status().Running {
		t.Fatalf("embedded stop: %+v", result)
	}
}
