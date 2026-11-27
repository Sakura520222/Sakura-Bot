package main

import (
	"context"
	"fmt"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
)

func manageWorkflowArchive(ctx context.Context, action string) error {
	switch action {
	case "status", "enable", "disable", "restore":
	default:
		return fmt.Errorf("工作流归档操作须为 status、enable、disable 或 restore")
	}
	manager := db.NewMain(config.Default())
	if err := manager.OpenMain(ctx); err != nil {
		return err
	}
	defer manager.Close()
	store := automation.New(manager.PlatformDB(), database.DialectMySQL, nil)
	var restored int64
	switch action {
	case "enable", "disable", "restore":
		if err := store.SetArchiveEnabled(ctx, action == "enable"); err != nil {
			return err
		}
	}
	if action == "restore" {
		for {
			batch, cancel := context.WithTimeout(ctx, 30*time.Second)
			count, err := store.RestoreArchiveBatch(batch)
			cancel()
			if err != nil {
				return err
			}
			if count == 0 {
				break
			}
			restored += int64(count)
		}
	}
	status, err := store.ArchiveStatus(ctx)
	if err != nil {
		return err
	}
	if action == "restore" && (status.Enabled || status.Runs != 0) {
		return fmt.Errorf("工作流归档未完全恢复")
	}
	fmt.Printf("workflow_archive_enabled=%t archived_runs=%d restored_runs=%d\n", status.Enabled, status.Runs, restored)
	return nil
}
