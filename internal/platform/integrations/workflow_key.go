// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package integrations

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func keyGeneration(tokenHash []byte) string {
	sum := sha256.Sum256(append([]byte("sakura-workflow-key-generation-v1\x00"), tokenHash...))
	return hex.EncodeToString(sum[:])
}

// WorkflowKeyCurrent checks the exact workflow credential generation in the
// caller's transaction. The caller owns membership and resource authorization.
// MySQL keeps a shared lock on the key until the workflow change commits.
func WorkflowKeyCurrent(ctx context.Context, query func(context.Context, string, ...any) (*sql.Row, error),
	dialect database.Dialect, now func() time.Time, scope tenant.Context, id, generation string) (bool, error) {
	if query == nil || now == nil || scope.TenantID == "" || scope.CommunityID == "" || scope.ActorID == "" ||
		!publicID.MatchString(id) || len(generation) != sha256.Size*2 {
		return false, nil
	}
	q := `SELECT token_hash,scopes,expires_at FROM tenant_api_keys
		WHERE tenant_id=? AND community_id=? AND actor_id=? AND id=?`
	if dialect == database.DialectMySQL {
		q += " FOR SHARE"
	}
	row, err := query(ctx, q, scope.TenantID, scope.CommunityID, scope.ActorID, id)
	if err != nil {
		return false, err
	}
	var hash, rawScopes []byte
	var expires int64
	if err := row.Scan(&hash, &rawScopes, &expires); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if len(hash) != sha256.Size || subtle.ConstantTimeCompare([]byte(keyGeneration(hash)), []byte(generation)) != 1 ||
		expires != 0 && expires <= now().Unix() {
		return false, nil
	}
	var scopes []string
	if err := json.Unmarshal(rawScopes, &scopes); err != nil {
		return false, err
	}
	return slices.Contains(scopes, "workflows.run"), nil
}
