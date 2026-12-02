// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package mainbot assembles and supervises the main Bot process.
package mainbot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/filelock"
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/process"
	"github.com/Sakura520222/Sakura-Bot/internal/qaruntime"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/webapi"
	"github.com/gotd/td/telegram"
)

type Options struct {
	OriginalWorker bool
	WebOnly        bool
	LoginUserBot   bool
	AllInOne       bool
	configureMain  func(*telegram.Options)
	assistantAPI   qaruntime.TelegramAPI
}

func Run(ctx context.Context, opts Options) error {
	return run(ctx, config.Default(), opts)
}

func run(ctx context.Context, cfg *config.Config, opts Options) error {
	if err := ensureConfig(ctx, cfg.ConfigPath()); err != nil {
		return err
	}
	initialize := cfg.InitForService
	if opts.WebOnly || opts.LoginUserBot {
		initialize = cfg.Init
	}
	if err := initialize(); err != nil {
		return err
	}
	if opts.AllInOne {
		externalWorkers, err := cfg.ExternalPlatformWorkers()
		if err != nil {
			return err
		}
		if opts.OriginalWorker || opts.WebOnly || opts.LoginUserBot || cfg.IsSaaSMode() || cfg.QABotExternal() || cfg.QAUsesWebhook() || externalWorkers {
			return errors.New("--all-in-one requires self-hosted deployment, local workers and polling QA")
		}
	}
	if opts.OriginalWorker && (!cfg.InPlaceSaaS() || !cfg.MainWebhookTransport() || cfg.QABotEnabled() && !cfg.QABotExternal()) {
		return errors.New("original worker requires in-place SaaS, the main webhook transport, and an external QA process when QA is enabled")
	}
	logger, _, err := logging.Setup(logging.SetupMainOptionsFromEnv(cfg.Env))
	if err != nil {
		return err
	}
	slog.SetDefault(logger)
	i18n.SetLanguage(cfg.Language())
	if opts.AllInOne {
		tg.MenuAppeal = i18n.T("appeal.menu", nil)
	}
	if level, ok := cfg.RawSnapshot()["log_level"].(string); ok {
		logging.SetDefaultLevel(level)
	}
	if opts.WebOnly {
		return serveWeb(ctx, cfg, logger, webapi.New(webapi.Deps{
			Config: cfg, Logger: logger, StaticDir: webStaticDir(),
		}))
	}

	apiID, err := cfg.TelegramAPIID()
	if err != nil {
		return err
	}
	hash := cfg.TelegramAPIHash()
	if hash == "" {
		return errors.New("缺少 API_HASH")
	}
	userOpts := mtproto.UserBotOptions{
		APIID: apiID, APIHash: hash, PhoneNumber: cfg.UserBotPhoneNumber(),
		SessionPath: cfg.UserBotSessionPath(), Enabled: cfg.UserBotEnabled(),
		FallbackToBot: cfg.UserBotFallbackToBot(), Logger: logger,
	}
	if opts.LoginUserBot {
		userOpts.Enabled = true
		user := mtproto.NewUserBotManager(userOpts)
		defer user.Stop()
		return user.Start(ctx)
	}

	token := cfg.TelegramBotToken()
	if token == "" {
		return errors.New("缺少 BOT_TOKEN")
	}
	for ctx.Err() == nil {
		runCtx, stop := context.WithCancel(ctx)
		var restart atomic.Bool
		var restartGroup atomic.Bool
		var pendingRelease atomic.Pointer[stagedRelease]
		requestRestart := func(reason string) {
			logger.Info("正在重启主 Bot", "reason", reason)
			if reason == config.ApplyDeploymentEnvironment && cfg.InPlaceSaaS() && os.Getenv(process.ServiceGroupChildEnv) == "true" {
				restartGroup.Store(true)
			}
			restart.Store(true)
			stop()
		}
		requestReleaseRestart := func(reason, executable, staticDir string) {
			pendingRelease.Store(&stagedRelease{executable: executable, staticDir: staticDir})
			requestRestart(reason)
		}
		err := runBot(runCtx, stop, requestRestart, requestReleaseRestart, cfg, logger, mtproto.BotOptions{
			APIID: apiID, APIHash: hash, BotToken: token,
			SessionPath: filepath.Join(cfg.DataDirectory(), "sessions", "bot_session"),
			Logger:      logger, Configure: opts.configureMain,
		}, userOpts, opts)
		stop()
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		if staged := pendingRelease.Load(); staged != nil && ctx.Err() == nil {
			return restartRelease(*staged)
		}
		if restartGroup.Load() && ctx.Err() == nil {
			return process.ErrServiceGroupReload
		}
		if !restart.Load() {
			break
		}
	}
	return nil
}

type stagedRelease struct {
	executable string
	staticDir  string
}

const staticDirEnv = "SAKURA_WEB_DIST"

func webStaticDir() string {
	if dir := os.Getenv(staticDirEnv); dir != "" {
		return dir
	}
	return filepath.Join("web", "dist")
}

func ensureConfig(ctx context.Context, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lock, err := filelock.Acquire(wait, path+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString("{}\n")
	if err := errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

func serveWeb(ctx context.Context, cfg *config.Config, logger *slog.Logger, handler http.Handler) error {
	addr := net.JoinHostPort(cfg.WebUIHost(), strconv.Itoa(cfg.WebUIPort()))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("启动 WebUI: %w", err)
	}
	srv := &http.Server{
		Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
		case <-stopped:
			return
		}
		grace, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(grace); err != nil {
			_ = srv.Close()
		}
	}()
	logger.Info("WebUI 已启动", "address", listener.Addr().String())
	err = srv.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		<-done
		return nil
	}
	return err
}
