// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mainbot

import (
	"context"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"time"
)

// A replica can wait without opening the original Telegram session or its filesystem indexes.
func acquireOriginalLease(ctx context.Context, m *db.Manager, stop context.CancelFunc, standby bool) (func(), error) {
	for {
		release, e := m.HoldMainBotLease(ctx, stop)
		if !standby || !errors.Is(e, db.ErrMainBotLeaseBusy) {
			return release, e
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
