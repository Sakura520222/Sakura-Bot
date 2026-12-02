// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/guardstate"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/mainbot"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelidentity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/runtimeconfig"
	"github.com/Sakura520222/Sakura-Bot/internal/process"
	"github.com/Sakura520222/Sakura-Bot/internal/version"
	"github.com/Sakura520222/Sakura-Bot/internal/webapi"
)

func main() {
	logging.InstallProcessLogger("main")
	os.Exit(run())
}

func run() int {
	showVersion := flag.Bool("version", false, "显示版本")
	adoptMedia := flag.Bool("adopt-local-media", false, "验证并迁移原租户本地媒体到已配置的 S3 桶")
	backfill := flag.Bool("backfill-channel-ids", false, "分批补齐原租户历史记录的 Telegram 频道标识")
	guardBackfill := flag.Bool("backfill-guard-state", false, "分批复制原 Guard 名单、申诉草稿和助手心跳至租户表")
	adoptGuardGroups := flag.String("adopt-original-guard-groups", "", "迁移旧 Guard 的已启用群组。用 check 核对，或提供核对结果中的 plan_sha256 以执行")
	controlPlane := flag.Bool("control-plane", false, "启动托管控制台/API 服务")
	setupOwner := flag.String("bootstrap-owner", "", "从服务器初始化本地平台所有者，值为用户名")
	ownerPasswordFile := flag.String("owner-password-file", "", "本地所有者密码文件，仅用于 --bootstrap-owner")
	restoreConfig := flag.Int64("restore-default-config", 0, "将保留的配置版本恢复为新的当前版本")
	expectedConfig := flag.Int64("expected-config-version", 0, "恢复前当前版本的乐观锁校验")
	importConfig := flag.Bool("migrate-default-config", false, "幂等导入默认租户的本地运行配置")
	migrateDeploymentEnv := flag.String("migrate-deployment-env", "", "核对已入库的 .env 配置。用 check 核对，或提供结果中的 plan_sha256 以备份并移出已入库的键")
	exportState := flag.String("export-deployment-state", "", "导出默认租户配置、总结和投票状态到新的私有目录")
	exportConfig := flag.String("export-default-config", "", "将当前运行配置导出到新建的私有文件以便回切")
	migratePlatform := flag.Bool("migrate-platform", false, "执行平台数据库版本迁移后退出")
	workflowArchive := flag.String("workflow-archive", "", "管理工作流归档：status、enable、disable 或 restore")
	prepareMainWebhook := flag.Bool("prepare-main-webhook", false, "使用候选配置核对并记录原主 Bot 的 Webhook 切换条件")
	webOnly := flag.Bool("web-only", false, "仅启动 WebUI，不连接 Telegram 或 MySQL")
	allInOne := flag.Bool("all-in-one", false, "自部署时在主进程运行助手、控制台和工作任务")
	loginUserBot := flag.Bool("login-userbot", false, "交互登录 UserBot 并保存会话")
	migrateVectors := flag.Bool("migrate-vectors", false, "停机时从旧 ChromaDB 创建 SQLite 向量库")
	verifyVectors := flag.Bool("verify-vectors", false, "校验旧 ChromaDB 与 SQLite 向量库的一致性")
	flag.Parse()
	if *showVersion {
		fmt.Println(version.Version)
		return 0
	}
	modes := 0
	for _, enabled := range []bool{*guardBackfill, *adoptGuardGroups != "", *backfill, *adoptMedia, *restoreConfig != 0, *exportState != "", *importConfig, *migrateDeploymentEnv != "", *exportConfig != "", *controlPlane, *setupOwner != "", *migratePlatform, *workflowArchive != "", *prepareMainWebhook, *webOnly, *loginUserBot, *migrateVectors, *verifyVectors, *allInOne} {
		if enabled {
			modes++
		}
	}
	if (*restoreConfig != 0) != (*expectedConfig != 0) || *restoreConfig < 0 || *expectedConfig < 0 || flag.NArg() != 0 || modes > 1 || (*setupOwner == "") != (*ownerPasswordFile == "") {
		flag.Usage()
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *adoptGuardGroups != "" {
		expected := *adoptGuardGroups
		if expected == "check" {
			expected = ""
		} else if _, err := hex.DecodeString(expected); len(expected) != 64 || err != nil {
			flag.Usage()
			return 2
		}
		cfg := config.Default()
		manager := db.NewMain(cfg)
		if err := manager.OpenMain(ctx); err != nil {
			slog.Error("打开群组迁移数据库失败", "error", err)
			return 1
		}
		defer manager.Close()
		report, err := webapi.AdoptOriginalGuardGroups(ctx, cfg, manager.PlatformDB(), expected)
		if err != nil {
			slog.Error("原 Guard 群组迁移失败", "error", err)
			return 1
		}
		if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
			slog.Error("写入群组迁移结果失败", "error", err)
			return 1
		}
		return 0
	}
	if *guardBackfill {
		manager := db.NewMain(config.Default())
		if err := manager.OpenMain(ctx); err != nil {
			slog.Error("打开 Guard 数据库失败", "error", err)
			return 1
		}
		defer manager.Close()
		n, err := guardstate.Import(ctx, manager.DB)
		if err != nil {
			slog.Error("原 Guard 数据迁移中断", "copied", n, "error", err)
			return 1
		}
		slog.Info("原 Guard 数据校准完成", "copied", n)
		return 0
	}
	if *backfill {
		cfg := config.Default()
		manager := db.NewMain(cfg)
		if err := manager.OpenMain(ctx); err != nil {
			slog.Error("连接频道数据库失败", "error", err)
			return 1
		}
		defer manager.Close()
		detach, err := runtimeconfig.Attach(ctx, cfg, manager.PlatformDB(), database.DialectMySQL, nil)
		if err != nil {
			slog.Error("读取原租户运行配置失败", "error", err)
			return 1
		}
		defer detach()
		_, _, _, botPeers := mtproto.NormalizeSessionPaths(filepath.Join(cfg.DataDirectory(), "sessions", "bot_session"))
		_, _, _, userPeers := mtproto.NormalizeSessionPaths(cfg.UserBotSessionPath())
		result, err := channelidentity.Backfill(ctx, manager.DB, cfg.Channels(), []string{botPeers, userPeers})
		if err != nil {
			slog.Error("频道标识回填中断", "result", result, "error", err)
			return 1
		}
		slog.Info("频道标识回填完成", "result", result)
		return 0
	}
	if *adoptMedia {
		cfg := config.Default()
		manager := db.NewMain(cfg)
		if err := manager.OpenMain(ctx); err != nil {
			slog.Error("打开媒体数据库失败", "error", err)
			return 1
		}
		defer manager.Close()
		count, err := mediaassets.AdoptLocalMedia(ctx, cfg, manager.DB)
		if err != nil {
			slog.Error("迁移本地媒体失败", "verified_objects", count, "error", err)
			return 1
		}
		slog.Info("本地媒体已校验并接入目标存储", "verified_objects", count)
		return 0
	}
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
	if *migrateDeploymentEnv != "" {
		if err := migrateDeploymentEnvironment(ctx, config.Default(), *migrateDeploymentEnv); err != nil {
			slog.Error("迁移部署配置失败", "error", err)
			return 1
		}
		return 0
	}
	if *restoreConfig != 0 || *importConfig || *exportConfig != "" || *exportState != "" {
		cfg := config.Default()
		manager := db.NewMain(cfg)
		if err := manager.OpenMain(ctx); err != nil {
			slog.Error("连接配置数据库失败", "error", err)
			return 1
		}
		defer manager.Close()
		if *importConfig {
			if err := manager.RunVersionedMigrations(ctx); err != nil {
				slog.Error("平台迁移失败", "error", err)
				return 1
			}
		}
		var err error
		if *restoreConfig != 0 {
			err = runtimeconfig.Restore(ctx, cfg, manager.PlatformDB(), *restoreConfig, *expectedConfig)
		} else if *exportState != "" {
			err = runtimeconfig.ExportDeployment(ctx, cfg, manager.PlatformDB(), *exportState)
		} else {
			err = runtimeconfig.Maintain(ctx, cfg, manager.PlatformDB(), *exportConfig)
		}
		if err != nil {
			slog.Error("共享配置操作失败", "error", err)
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
	if *prepareMainWebhook {
		if err := mainbot.PrepareMainWebhook(ctx, config.Default()); err != nil {
			slog.Error("原主 Bot Webhook 切换条件未通过", "error", err)
			return 1
		}
		slog.Info("原主 Bot Webhook 切换检查已记录")
		return 0
	}
	if *workflowArchive != "" {
		if err := manageWorkflowArchive(ctx, *workflowArchive); err != nil {
			slog.Error("工作流归档操作失败", "error", err)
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
	if err := mainbot.Run(ctx, mainbot.Options{WebOnly: *webOnly, LoginUserBot: *loginUserBot, AllInOne: *allInOne}); err != nil {
		if errors.Is(err, process.ErrServiceGroupReload) {
			return process.ServiceGroupReloadExitCode
		}
		slog.Error("主 Bot 已退出", "error", err)
		return 1
	}
	return 0
}

func migrateDeploymentEnvironment(ctx context.Context, cfg *config.Config, confirmation string) error {
	if !cfg.InPlaceSaaS() {
		return config.ErrDeploymentEnvironmentUnavailable
	}
	manager := db.NewMain(cfg)
	if err := manager.OpenMain(ctx); err != nil {
		return err
	}
	defer manager.Close()
	keys, err := runtimeconfig.KeyRing(cfg, true)
	if err != nil {
		return err
	}
	detach, err := runtimeconfig.AttachExistingDeploymentEnvironment(ctx, cfg, manager.ScopedDB(), keys, database.DialectMySQL)
	if err != nil {
		return err
	}
	defer detach()
	plan, err := cfg.MigrateDeploymentEnvironmentFile(ctx, confirmation)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(plan)
}
