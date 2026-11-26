// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

// AuthorizedUserBotOwnerSQL is evaluated with a tenant_userbots row aliased a.
const AuthorizedUserBotOwnerSQL = `EXISTS (
 SELECT 1 FROM tenant_members m JOIN platform_users u ON u.id=m.user_id JOIN user_identities i ON i.user_id=u.id
 WHERE m.tenant_id=a.tenant_id AND m.user_id=a.owner_id AND m.status='active'
   AND m.role IN ('tenant_owner','tenant_admin') AND u.status='active'
   AND i.provider='telegram_oidc' AND HEX(i.subject)=HEX(CAST(a.telegram_user_id AS CHAR))
)`
