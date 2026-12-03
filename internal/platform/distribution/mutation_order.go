// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package distribution

import (
	"context"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// nextForwardingMutationSeq assigns an order in the transaction that already
// owns the forwarding rule and saves the accepted source mutation.
func nextForwardingMutationSeq(ctx context.Context, tx *database.TenantTx, r Rule) (int64, error) {
	if r.Tenant != tx.TenantID() {
		return 0, tenant.ErrCrossTenantAccess
	}
	args := []any{r.Tenant, r.Community, r.ID}
	result, err := tx.ExecContext(ctx, `UPDATE forwarding_rules SET mutation_tail=mutation_tail+1
		WHERE tenant_id=? AND community_id=? AND id=?`, args...)
	if err != nil {
		return 0, err
	}
	if count, err := result.RowsAffected(); err != nil {
		return 0, err
	} else if count != 1 {
		return 0, ErrMissing
	}
	row, err := tx.QueryRowContext(ctx, `SELECT mutation_tail FROM forwarding_rules
		WHERE tenant_id=? AND community_id=? AND id=?`, args...)
	if err != nil {
		return 0, err
	}
	var seq int64
	err = row.Scan(&seq)
	return seq, err
}
