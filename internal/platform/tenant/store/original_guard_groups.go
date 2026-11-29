// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// VerifiedOriginalGuardGroup is an existing Guard group whose Bot and
// administrator permissions have been verified for the in-place migration.
type VerifiedOriginalGuardGroup struct {
	ChatID int64
	VerifiedChat
}

// BindOriginalGuardGroups adds the verified assets in one transaction. A
// concurrent binding rolls the batch back through the existing unique key.
func (r *Repository) BindOriginalGuardGroups(ctx context.Context, groups []VerifiedOriginalGuardGroup) ([]string, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return nil, err
	}
	if tc.TenantID != tenant.DefaultTenantID || tc.CommunityID != tenant.DefaultCommunityID || !tc.HasRole(tenant.RolePlatformOwner) {
		return nil, tenant.ErrCrossTenantAccess
	}
	ids := make([]string, 0, len(groups))
	if len(groups) == 0 {
		return ids, nil
	}
	err = r.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		active, err := tx.QueryRowContext(ctx, `SELECT id AS tenant_id FROM tenants WHERE id=? AND status='active' FOR SHARE`, tc.TenantID)
		if err != nil {
			return err
		}
		var id string
		if err := active.Scan(&id); err != nil {
			return err
		}
		for _, group := range groups {
			chatID, err := tenant.ToCanonicalChannelID(group.ChatID)
			if err != nil || chatID != group.ChatID || chatID >= 0 ||
				(group.Type != tenant.ChatTypeGroup && group.Type != tenant.ChatTypeSupergroup) {
				return ErrInvalidBindChat
			}
			chat := newManagedChat(tc.TenantID, tc.CommunityID, chatID, group.Type, group.Title, group.Username)
			if err := insertManagedChat(ctx, tx, chat); err != nil {
				return err
			}
			ids = append(ids, chat.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}
