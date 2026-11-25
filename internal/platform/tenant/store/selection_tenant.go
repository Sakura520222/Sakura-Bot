// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"database/sql"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"math"
	"time"
)

// SelectionTenant stamps the durable inbox receipt with its original tenant.
// This also makes private pending selections subject to that tenant's erasure.
func (o *OnboardingService) SelectionTenant(ctx context.Context, botID, user int64, request int32) (string, error) {
	if request == 0 || request == math.MinInt32 {
		return "", nil
	}
	if request < 0 {
		request = -request
	}
	expected, _ := tenant.FromContext(ctx)
	var tid string
	err := o.repo.platform.Raw().QueryRowContext(ctx, `SELECT b.tenant_id FROM chat_bind_challenges b JOIN tenants t ON t.id=b.tenant_id AND t.status='active'
 WHERE b.bot_id=? AND b.telegram_user_id=? AND b.picker_id=? AND b.telegram_chat_id IS NULL AND b.expires_at>? AND (?='' OR b.tenant_id=?)`, botID, user, request, time.Now().UTC().Format(dbTimeLayout), expected.TenantID, expected.TenantID).Scan(&tid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return tid, err
}
