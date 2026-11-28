// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package qaruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
)

func startQAJobs(ctx context.Context, cfg *config.Config, manager *db.Manager, appeals, notifications func(context.Context), log *slog.Logger) func() {
	work, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if !cfg.QAUsesWebhook() {
			runQAJobs(work, appeals, notifications)
			return
		}
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-timer.C:
			}
			if err := holdQAJobs(work, manager, !cfg.MultiReplicaEnabled(), appeals, notifications); err != nil &&
				work.Err() == nil && !errors.Is(err, db.ErrQANotificationLeaseBusy) {
				log.Warn("QA 后台通知任务稍后重试", "type", fmt.Sprintf("%T", err))
			}
			timer.Reset(2 * time.Second)
		}
	}()
	return func() { stop(); <-done }
}

func holdQAJobs(ctx context.Context, manager *db.Manager, legacyReservations bool, appeals, notifications func(context.Context)) error {
	work, stop := context.WithCancel(ctx)
	defer stop()
	release, err := manager.HoldQANotificationLease(work, stop)
	if err != nil {
		return err
	}
	defer release()
	if legacyReservations {
		if err := manager.RecoverReservations(work); err != nil {
			return err
		}
	}
	if err := manager.RecoverNotificationDeliveries(work); err != nil {
		return err
	}
	runQAJobs(work, appeals, notifications)
	return nil
}

func runQAJobs(ctx context.Context, appeals, notifications func(context.Context)) {
	var jobs sync.WaitGroup
	jobs.Go(func() { appeals(ctx) })
	jobs.Go(func() { notifications(ctx) })
	jobs.Wait()
}
