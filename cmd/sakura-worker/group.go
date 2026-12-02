// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/process"
	"golang.org/x/sync/errgroup"
)

type childRole struct {
	name string
	args []string
}

// The original single-container deployment keeps its full WebUI and Telegram
// commands. Each account has only one receiver, and only sakura-main serves the UI.
func originalRoles(cfg *config.Config) ([]childRole, error) {
	external, e := cfg.ExternalPlatformWorkers()
	if e != nil {
		return nil, e
	}
	if !cfg.InPlaceSaaS() || !external {
		return nil, errors.New("the original service group requires in-place SaaS and external platform workers")
	}
	if e = cfg.ValidateMainTransport(); e != nil {
		return nil, e
	}
	if e = cfg.ValidateQATransport(); e != nil {
		return nil, e
	}
	roles := []childRole{{name: "sakura-main"}, {name: "sakura-worker", args: []string{"--role", "platform"}}}
	if cfg.QABotEnabled() {
		if !cfg.QAUsesWebhook() || !cfg.QABotExternal() {
			return nil, errors.New("the original service group requires the enabled QA account to use external webhook consumption")
		}
		roles = append(roles, childRole{name: "sakura-qa"})
	}
	return roles, nil
}

func superviseOriginal(ctx context.Context, cfg *config.Config) error {
	roles, e := originalRoles(cfg)
	if e != nil {
		return e
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	for ctx.Err() == nil {
		if err := runOriginalRoles(ctx, exe, roles); !errors.Is(err, process.ErrServiceGroupReload) {
			return err
		}
		slog.Info("重新加载原服务进程组")
	}
	return nil
}

func runOriginalRoles(ctx context.Context, exe string, roles []childRole) error {
	group, run := errgroup.WithContext(ctx)
	for _, role := range roles {
		path := filepath.Join(filepath.Dir(exe), role.name)
		if runtime.GOOS == "windows" {
			path += ".exe"
		}
		group.Go(func() error {
			cmd := exec.CommandContext(run, path, role.args...)
			cmd.Env = append(os.Environ(), process.ServiceGroupChildEnv+"=true")
			cmd.Stdin = nil
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			cmd.Cancel = func() error {
				if runtime.GOOS == "windows" {
					return cmd.Process.Kill()
				}
				return cmd.Process.Signal(syscall.SIGTERM)
			}
			cmd.WaitDelay = 20 * time.Second
			slog.Info("启动原服务角色", "program", role.name, "args", role.args)
			err := cmd.Run()
			if run.Err() != nil {
				return nil
			}
			var exit *exec.ExitError
			if role.name == "sakura-main" && errors.As(err, &exit) && exit.ExitCode() == process.ServiceGroupReloadExitCode {
				return process.ErrServiceGroupReload
			}
			if err == nil {
				return fmt.Errorf("original service role %s stopped", role.name)
			}
			return fmt.Errorf("original service role %s: %w", role.name, err)
		})
	}
	return group.Wait()
}
