// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/edgeclient"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/mainbot"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"github.com/Sakura520222/Sakura-Bot/internal/version"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "edge" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		e := edgeclient.Command(ctx, os.Args[2:])
		stop()
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		return
	}
	logging.InstallProcessLogger("worker")
	show := flag.Bool("version", false, "show version")
	role := flag.String("role", "userbots", "worker role: platform, original, service-group or userbots")
	flag.Parse()
	if *show {
		fmt.Println(version.Version)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var e error
	switch *role {
	case "service-group":
		e = superviseOriginal(ctx, config.Default())
	case "platform":
		e = mainbot.RunPlatformWorker(ctx, config.Default())
	case "original":
		e = mainbot.Run(ctx, mainbot.Options{OriginalWorker: true})
	case "userbots":
		e = run(ctx)
	default:
		e = fmt.Errorf("unknown worker role %q", *role)
	}
	if e != nil {
		slog.Error("Worker 启动失败", "role", *role, "error", e)
		os.Exit(1)
	}
}
func run(ctx context.Context) error {
	cfg := config.Default()
	transport, e := userbotpool.TelegramFromConfig(cfg)
	if e != nil {
		return e
	}
	manager := db.NewMain(cfg)
	if e := manager.OpenMain(ctx); e != nil {
		return e
	}
	defer manager.Close()
	if e := manager.RunVersionedMigrations(ctx); e != nil {
		return e
	}
	defer opmetrics.Start(ctx, manager.PlatformDB(), slog.Default())()
	pool, e := userbotpool.Open(cfg, manager.PlatformDB(), database.DialectMySQL)
	if e != nil {
		return e
	}
	if pool == nil {
		return fmt.Errorf("worker requires SAKURA_DEPLOY_MODE=saas and SAKURA_HOSTED_USERBOTS=true")
	}
	return pool.Run(ctx, transport, slog.Default())
}
