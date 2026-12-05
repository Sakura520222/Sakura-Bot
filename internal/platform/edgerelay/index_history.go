// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgerelay

import (
	"context"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// IndexHistoryPin fixes the authorization and index generation of an Edge job.
// It is platform-only and is never included in a device response.
type IndexHistoryPin struct {
	MainBotID, Revision, Generation int64
}

func (p IndexHistoryPin) valid() bool {
	return p.MainBotID > 0 && p.Revision > 0 && p.Generation > 0
}

// IndexHistoryHooks authorize and independently read Telegram posts outside a
// transaction. Gate and Import run inside the transaction that commits a page.
type IndexHistoryHooks struct {
	Authorize func(context.Context, tenant.ManagedChat, int64) (IndexHistoryPin, error)
	Verify    func(context.Context, tenant.ManagedChat, int64, []int64) (IndexHistoryPin, []knowledgearchive.Mutation, error)
	Gate      func(context.Context, *database.TenantTx, tenant.ManagedChat, IndexHistoryPin, int64) error
	Import    func(context.Context, *database.TenantTx, tenant.ManagedChat, knowledgearchive.VerifiedIndexHistory) (int, error)
}

func (h IndexHistoryHooks) ready() bool {
	return h.Authorize != nil && h.Verify != nil && h.Gate != nil && h.Import != nil
}

// Older servers only claim queued and cannot reinterpret an index job as a
// legacy private archive import after a server rollback.
const indexHistoryQueued = "index_queued"

func (w Work) pendingState() string {
	if w.index.valid() {
		return indexHistoryQueued
	}
	return "queued"
}
