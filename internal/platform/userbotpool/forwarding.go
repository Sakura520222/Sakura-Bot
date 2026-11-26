// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/gotd/td/tgerr"
)

type replayForwarding func(context.Context, distribution.ReconciliationReader, string) (distribution.ReconciliationResult, error)

type forwardingTransport interface {
	ReadForwarding(context.Context, Access, distribution.ReconciliationWork, Peer, replayForwarding) (forwardPage, error)
}

type forwardPage struct {
	result distribution.ReconciliationResult
	peer   Peer
	name   string
	next   []byte
}

func (s *Store) forwardingDue() string {
	bot := strconv.FormatInt(s.senderBotID, 10)
	return ` OR EXISTS (
 SELECT 1 FROM forwarding_rules r
 JOIN managed_chats t ON t.tenant_id=r.tenant_id AND t.community_id=r.community_id AND t.id=r.target_asset AND t.enabled=TRUE AND t.chat_type='channel'
 LEFT JOIN forward_reconciliation f ON f.tenant_id=r.tenant_id AND f.community_id=r.community_id AND f.rule_id=r.id AND f.side='source'
 WHERE r.tenant_id=a.tenant_id AND r.source_userbot=a.id AND r.enabled=TRUE
   AND (f.rule_id IS NULL OR f.bot_id<>` + bot + ` OR (f.lease_until<=` + s.clockSQL() + ` AND f.due_at<=` + s.clockSQL() + `))
)`
}

func (s *Store) collectForwarding(ctx context.Context, l lease, access Access, api forwardingTransport) (bool, error) {
	work, err := s.distribution.ClaimUserBotReconciliation(l.ctx(ctx), s.senderBotID, l.id)
	if err != nil || work == nil {
		return false, err
	}
	var page forwardPage
	entitlement := s.bill.CheckResourceEntitlement(l.ctx(ctx), "userbots", 1)
	if entitlement != nil {
		if !errors.Is(entitlement, billing.ErrEntitlementExceeded) && !errors.Is(entitlement, billing.ErrSubscriptionReadOnly) {
			return true, entitlement
		}
		page.result = distribution.ReconciliationResult{State: distribution.ReconciliationUnavailable, Delay: 5 * time.Minute, Earliest: 5 * time.Minute}
	} else {
		peer, err := s.readForwardingPeer(ctx, l, work.Rule.External.ID)
		if err != nil {
			return true, err
		}
		access.Guard = func(c context.Context) error {
			if err := s.guard(c, l, ""); err != nil {
				return err
			}
			return s.distribution.GuardCollected(c, *work)
		}
		page, err = api.ReadForwarding(ctx, access, *work, peer, func(c context.Context, reader distribution.ReconciliationReader, name string) (distribution.ReconciliationResult, error) {
			return s.distribution.ReadReconciliation(c, reader, *work, name)
		})
		if errors.Is(err, ErrReauth) || errors.Is(err, ErrMismatch) {
			return true, s.failure(ctx, l, "", err)
		}
		if errors.Is(err, distribution.ErrConflict) || errors.Is(err, ErrLease) || ctx.Err() != nil {
			return true, nil
		}
		if err != nil {
			delay, state := time.Minute, distribution.ReconciliationUnavailable
			if errors.Is(err, ErrProtected) {
				delay, state = 5*time.Minute, distribution.ReconciliationProtected
			}
			if wait, ok := tgerr.AsFloodWait(err); ok {
				delay = max(delay, wait)
				if err := s.update(ctx, l, "next_ms="+s.clockSQL()+"+?", delay.Milliseconds()); err != nil {
					return true, err
				}
			}
			page = forwardPage{result: distribution.ReconciliationResult{State: state, Delay: delay, Earliest: delay}}
		}
	}
	return true, s.distribution.FinishCollected(ctx, *work, page.result, func(c context.Context, tx *database.TenantTx) error {
		return s.commitForwardingAccount(c, tx, l, work.Rule, page)
	})
}

func (s *Store) readForwardingPeer(ctx context.Context, l lease, sourceID string) (Peer, error) {
	var box string
	err := s.db.Raw().QueryRowContext(ctx, `SELECT peer_box FROM userbot_external_peer_cache
 WHERE tenant_id=? AND account_id=? AND source_id=? AND generation=?`, l.tid, l.id, sourceID, l.generation).Scan(&box)
	if errors.Is(err, sql.ErrNoRows) {
		return Peer{}, nil
	}
	if err != nil {
		return Peer{}, err
	}
	raw, err := s.openBox(l, "external-peer-"+sourceID, box)
	if err != nil {
		return Peer{}, err
	}
	var peer Peer
	err = json.Unmarshal(raw, &peer)
	return peer, err
}

func (s *Store) guardForwardingAccount(ctx context.Context, tx *database.TenantTx, l lease, rule distribution.Rule) error {
	if rule.Tenant != l.tid || rule.External == nil || rule.External.UserBot != l.id {
		return ErrLease
	}
	return s.guardAccountLease(ctx, tx, l)
}

func (s *Store) guardAccountLease(ctx context.Context, tx *database.TenantTx, l lease) error {
	row, err := tx.QueryRowContext(ctx, `SELECT a.id FROM tenant_userbots a WHERE a.tenant_id=? AND `+s.fenceWhere()+s.lock(), l.args()...)
	if err != nil {
		return err
	}
	var id string
	if err = row.Scan(&id); errors.Is(err, sql.ErrNoRows) {
		return ErrLease
	}
	return err
}

func (s *Store) commitForwardingAccount(ctx context.Context, tx *database.TenantTx, l lease, rule distribution.Rule, page forwardPage) error {
	if err := s.guardForwardingAccount(ctx, tx, l, rule); err != nil || len(page.next) == 0 {
		return err
	}
	session, err := s.seal(l, "session", page.next)
	if err != nil {
		return err
	}
	body, err := json.Marshal(page.peer)
	if err != nil {
		return err
	}
	box, err := s.seal(l, "external-peer-"+rule.External.ID, body)
	if err != nil {
		return err
	}
	upsert := `INSERT INTO userbot_external_peer_cache(tenant_id,account_id,source_id,generation,peer_box) VALUES(?,?,?,?,?)`
	if s.dialect == database.DialectMySQL {
		upsert += " ON DUPLICATE KEY UPDATE generation=VALUES(generation),peer_box=VALUES(peer_box)"
	} else {
		upsert += " ON CONFLICT(tenant_id,account_id,source_id) DO UPDATE SET generation=excluded.generation,peer_box=excluded.peer_box"
	}
	if _, err = tx.ExecContext(ctx, upsert, l.tid, l.id, rule.External.ID, l.generation, box); err != nil {
		return err
	}
	if page.name != rule.External.Username {
		if _, err = tx.ExecContext(ctx, `UPDATE external_source_chats SET username=?
 WHERE tenant_id=? AND community_id=? AND id=? AND telegram_chat_id=?`, page.name, l.tid, rule.Community, rule.External.ID, rule.SourceChat); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE tenant_userbots SET session_box=?,last_error='' WHERE tenant_id=? AND id=? AND generation=? AND fence=?`,
		session, l.tid, l.id, l.generation, l.key)
	return err
}
