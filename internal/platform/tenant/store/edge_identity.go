// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

// EdgeLiveOwnerSQL applies to queries whose device alias is d.
const EdgeLiveOwnerSQL = `EXISTS(SELECT 1 FROM tenants t JOIN tenant_members m ON m.tenant_id=t.id JOIN platform_users u ON u.id=m.user_id JOIN user_identities i ON i.user_id=u.id
 WHERE t.id=d.tenant_id AND t.status='active' AND m.user_id=d.owner_id AND m.status='active' AND m.role IN ('tenant_owner','tenant_admin') AND u.status='active' AND i.provider='telegram_oidc' AND HEX(i.subject)=HEX(CAST(d.telegram_user_id AS CHAR)))`
