// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package rolegrants

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// AuthorizeMember checks the current platform membership inside the business
// transaction. Telegram administrator or platform operator status alone is
// insufficient for these writes.
func (s *Store) AuthorizeMember(ctx context.Context, tx *database.TenantTx, community string, permission rbac.Permission, custom string) (bool, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil || !validID(community) || !validID(tc.ActorID) {
		return false, nil
	}
	row, err := tx.QueryRowContext(ctx, `SELECT m.role,COALESCE(g.role,'') FROM tenant_members m
		JOIN platform_users u ON u.id=m.user_id AND u.status='active'
		JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
		JOIN communities c ON c.tenant_id=m.tenant_id AND c.id=?
		LEFT JOIN team_community_grants g ON g.tenant_id=m.tenant_id AND g.user_id=m.user_id AND g.community_id=c.id
		WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' FOR SHARE`, community, tc.TenantID, tc.ActorID)
	if err != nil {
		return false, err
	}
	var role, grant string
	if err = row.Scan(&role, &grant); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	roles := []string{role}
	if role == tenant.RoleCommunityMember && grant != "" {
		roles = append(roles, grant)
	}
	subject := rbac.Subject{Authenticated: true, UserID: tc.ActorID, TenantID: tc.TenantID, Roles: roles}
	resource := rbac.Resource{TenantID: tc.TenantID, CommunityID: community}
	if rbac.Authorize(subject, permission, resource) == nil {
		return true, nil
	}
	if custom == "" {
		return false, nil
	}
	return s.InTenantTx(ctx, tx, community, custom, true)
}
