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
	"github.com/Sakura520222/Sakura-Bot/internal/mainbot"
	"github.com/Sakura520222/Sakura-Bot/internal/version"
)

func main() {
	os.Exit(run())
}

func run() int {
	showVersion := flag.Bool("version", false, "显示版本")
	controlPlane := flag.Bool("control-plane", false, "启动托管控制台/API 服务")
	setupOwner := flag.String("bootstrap-owner", "", "从服务器初始化本地平台所有者，值为用户名")
	ownerPasswordFile := flag.String("owner-password-file", "", "本地所有者密码文件，仅用于 --bootstrap-owner")
	migratePlatform := flag.Bool("migrate-platform", false, "执行平台数据库版本迁移后退出")
	webOnly := flag.Bool("web-only", false, "仅启动 WebUI，不连接 Telegram 或 MySQL")
	loginUserBot := flag.Bool("login-userbot", false, "交互登录 UserBot 并保存会话")
	migrateVectors := flag.Bool("migrate-vectors", false, "停机时从旧 ChromaDB 创建 SQLite 向量库")
	verifyVectors := flag.Bool("verify-vectors", false, "校验旧 ChromaDB 与 SQLite 向量库的一致性")
	flag.Parse()
	if *showVersion {
		fmt.Println(version.Version)
		return 0
	}
	modes := 0
	for _, enabled := range []bool{*controlPlane, *setupOwner != "", *migratePlatform, *webOnly, *loginUserBot, *migrateVectors, *verifyVectors} {
		if enabled {
			modes++
		}
	}
	if flag.NArg() != 0 || modes > 1 || (*setupOwner == "") != (*ownerPasswordFile == "") {
		flag.Usage()
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *controlPlane {
		if err := mainbot.RunControlPlane(ctx, config.Default()); err != nil {
			slog.Error("控制台退出", "error", err)
			return 1
		}
		return 0
	}
	if *setupOwner != "" {
		if err := mainbot.BootstrapOwner(ctx, config.Default(), *setupOwner, *ownerPasswordFile); err != nil {
			slog.Error("初始化本地所有者失败", "error", err)
			return 1
		}
		return 0
	}
	if *migratePlatform {
		manager := db.NewMain(config.Default())
		if err := manager.OpenMain(ctx); err != nil {
			slog.Error("迁移数据库连接失败", "error", err)
			return 1
		}
		defer manager.Close()
		if err := manager.RunVersionedMigrations(ctx); err != nil {
			slog.Error("平台数据库迁移失败", "error", err)
			return 1
		}
		return 0
	}
	if *migrateVectors || *verifyVectors {
		if err := mainbot.MigrateVectors(ctx, *verifyVectors, os.Stdout); err != nil {
			slog.Error("向量迁移或校验失败", "error", err)
			return 1
		}
		return 0
	}
	if err := mainbot.Run(ctx, mainbot.Options{WebOnly: *webOnly, LoginUserBot: *loginUserBot}); err != nil {
		slog.Error("主 Bot 已退出", "error", err)
		return 1
	}
	return 0
}
