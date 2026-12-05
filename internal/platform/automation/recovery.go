// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package automation

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const blockingHeadPageSize = 25

type BlockingHead struct {
	Run
	AssetID     string `json:"asset_id"`
	AssetName   string `json:"asset_name"`
	QueuedAfter int64  `json:"queued_after"`
	Attempts    int    `json:"attempts"`
	Reason      string `json:"reason,omitempty"`
}

type BlockingHeadPage struct {
	Items     []BlockingHead `json:"items"`
	Next      string         `json:"next,omitempty"`
	CanDecide bool           `json:"can_decide"`
}

// BlockingHeadsForMember lists the recoverable head of each ordered asset
// partition, independent of how many newer runs have been submitted.
func (s *Store) BlockingHeadsForMember(ctx context.Context, cid, after string) (BlockingHeadPage, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return BlockingHeadPage{}, err
	}
	lastAsset := ""
	if after != "" {
		if len(after) != base64.RawURLEncoding.EncodedLen(16) {
			return BlockingHeadPage{}, ErrInvalid
		}
		cursor, err := base64.RawURLEncoding.Strict().DecodeString(after)
		if err != nil {
			return BlockingHeadPage{}, ErrInvalid
		}
		lastAsset = hex.EncodeToString(cursor)
	}
	out := BlockingHeadPage{Items: []BlockingHead{}}
	options := &sql.TxOptions{ReadOnly: true}
	if s.dialect == database.DialectMySQL {
		options.Isolation = sql.LevelRepeatableRead
	}
	err = s.db.Scoped().WithTenantTx(ctx, options, func(tx *database.TenantTx) error {
		allowed, err := memberAllowed(ctx, tx.QueryRowContext, tc.TenantID, cid, tc.ActorID, false)
		if err != nil {
			return err
		}
		if !allowed {
			return ErrDenied
		}
		out.CanDecide, err = memberAllowed(ctx, tx.QueryRowContext, tc.TenantID, cid, tc.ActorID, true)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT r.id,r.workflow_id,r.version,COALESCE(w.name,''),r.state,r.step,r.updated_at,
			p.asset_id,COALESCE(m.title,''),p.tail_seq-p.head_seq,r.attempts,
			CASE WHEN r.state='failed' AND d.reason IN ('execution_failed','definition_unavailable') THEN d.reason ELSE '' END
			FROM event_partition_locks p
			JOIN event_outbox e ON e.tenant_id=p.tenant_id AND e.community_id=p.community_id
				AND e.asset_id=p.asset_id AND e.seq=p.head_seq
			JOIN workflow_runs r ON r.tenant_id=e.tenant_id AND r.community_id=e.community_id AND r.id=e.public_id
			LEFT JOIN workflows w ON w.tenant_id=r.tenant_id AND w.community_id=r.community_id AND w.id=r.workflow_id
			LEFT JOIN managed_chats m ON m.tenant_id=p.tenant_id AND m.community_id=p.community_id AND m.id=p.asset_id
			LEFT JOIN event_dead_letters d ON d.tenant_id=r.tenant_id AND d.run_id=r.id
			WHERE p.tenant_id=? AND p.community_id=? AND p.asset_id>? AND p.head_seq<=p.tail_seq
				AND r.state IN ('approval','failed')
			ORDER BY p.asset_id LIMIT ?`, tc.TenantID, cid, lastAsset, blockingHeadPageSize+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if len(out.Items) == blockingHeadPageSize {
				cursor, err := hex.DecodeString(out.Items[len(out.Items)-1].AssetID)
				if err != nil || len(cursor) != 16 {
					return errors.New("invalid asset ID in workflow recovery page")
				}
				out.Next = base64.RawURLEncoding.EncodeToString(cursor)
				break
			}
			var item BlockingHead
			if err := rows.Scan(&item.ID, &item.WorkflowID, &item.Version, &item.Name, &item.State, &item.Step, &item.At,
				&item.AssetID, &item.AssetName, &item.QueuedAfter, &item.Attempts, &item.Reason); err != nil {
				return err
			}
			out.Items = append(out.Items, item)
		}
		return rows.Err()
	})
	return out, err
}
