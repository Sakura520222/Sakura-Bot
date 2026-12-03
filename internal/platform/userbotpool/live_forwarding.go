// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
)

type liveForwardingTransport interface {
	Transport
	RunForwardingUpdates(context.Context, Access, []string, func(map[int64]int64), func(context.Context, Transport) error) ([]byte, error)
}

type liveSource struct {
	chat int64
	rule string
}

const liveSourceRoutes = ` FROM forwarding_rules r
 JOIN external_source_chats src ON src.tenant_id=r.tenant_id AND src.community_id=r.community_id AND src.id=r.external_source
 JOIN managed_chats dst ON dst.tenant_id=r.tenant_id AND dst.community_id=r.community_id AND dst.id=r.target_asset
   AND dst.enabled=TRUE AND dst.chat_type='channel'`

const liveSourcesDue = ` OR EXISTS (SELECT 1` + liveSourceRoutes + `
 WHERE r.tenant_id=a.tenant_id AND r.source_userbot=a.id AND r.enabled=TRUE AND src.telegram_chat_id<0)`

func (s *Store) liveSources(ctx context.Context, l lease) ([]liveSource, error) {
	rows, err := s.db.Raw().QueryContext(ctx, `SELECT src.telegram_chat_id,MIN(r.id)`+liveSourceRoutes+`
 WHERE r.tenant_id=? AND r.source_userbot=? AND r.enabled=TRUE AND src.telegram_chat_id<0
 GROUP BY src.telegram_chat_id ORDER BY src.telegram_chat_id`, l.tid, l.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sources []liveSource
	for rows.Next() {
		var src liveSource
		if err := rows.Scan(&src.chat, &src.rule); err != nil {
			return nil, err
		}
		sources = append(sources, src)
	}
	return sources, rows.Err()
}

// Telegram limits simultaneous public-channel short polls. Other authorized
// sources can still wake from their socket updates and use periodic catch-up.
const ChannelShortPollLimit = 10
const liveMaintenanceInterval = 30 * time.Second

func (s *Store) workLiveForwarding(ctx context.Context, l lease, access Access, api liveForwardingTransport) (bool, error) {
	sources, err := s.liveSources(ctx, l)
	if err != nil || len(sources) == 0 {
		return false, err
	}
	if err = s.bill.CheckResourceEntitlement(l.ctx(ctx), "userbots", 1); err != nil {
		if errors.Is(err, billing.ErrEntitlementExceeded) || errors.Is(err, billing.ErrSubscriptionReadOnly) {
			if _, worked, workErr := s.readyWork(ctx, l, access, api, 0); worked || workErr != nil {
				return true, workErr
			}
			return true, s.update(ctx, l, "last_error='plan_limit',next_ms="+s.clockSQL()+"+300000")
		}
		return true, err
	}
	chats := make([]int64, 0, len(sources))
	for _, src := range sources {
		chats = append(chats, src.chat)
	}
	hints := NewSourceHints(chats)
	shortPoll := make([]string, 0, min(len(sources), ChannelShortPollLimit))
	for _, src := range sources[:min(len(sources), ChannelShortPollLimit)] {
		shortPoll = append(shortPoll, src.rule)
		hints.Add(map[int64]int64{src.chat: 0})
	}
	flush := func(c context.Context) error {
		return s.distribution.WakeUserBotSources(l.ctx(c), l.id, s.senderBotID, hints.Take(), func(txCtx context.Context, tx *database.TenantTx) error {
			return s.guardAccountLease(txCtx, tx, l)
		})
	}
	next, err := api.RunForwardingUpdates(ctx, access, shortPoll, hints.Add, func(c context.Context, live Transport) error {
		return s.runLiveForwardingWork(c, l, access, live, sources, hints.Ready(), flush)
	})
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if flushErr := flush(ctx); flushErr != nil {
		return true, errors.Join(err, flushErr)
	}
	if errors.Is(err, errDeletedMemberWorkDeferred) {
		return true, nil
	}
	if err != nil {
		return true, s.failure(ctx, l, "", err)
	}
	if len(next) == 0 {
		return true, s.failure(ctx, l, "", ErrReauth)
	}
	box, err := s.seal(l, "session", next)
	if err != nil {
		return true, err
	}
	// Leave other ready accounts ahead in the existing next_ms ordering.
	nextSlot := s.clockSQL() + "+1000"
	return true, s.update(ctx, l, "session_box=?,next_ms=CASE WHEN next_ms<"+nextSlot+" THEN "+nextSlot+" ELSE next_ms END", box)
}

func (s *Store) runLiveForwardingWork(ctx context.Context, l lease, access Access, api Transport, sources []liveSource, wake <-chan struct{}, flush func(context.Context) error) error {
	maintenance := time.Now().Add(liveMaintenanceInterval)
	start := 0
	checkpoint, _ := api.(interface{ checkpointLiveSession(context.Context) error })
	_, scanDeletedMembers := api.(deletedMemberScanTransport)
	_, removeDeletedMembers := api.(deletedMemberRemovalTransport)
	for ctx.Err() == nil {
		if checkpoint != nil {
			if err := checkpoint.checkpointLiveSession(ctx); err != nil {
				return err
			}
		}
		if err := flush(ctx); err != nil {
			return err
		}
		if !time.Now().Before(maintenance) {
			current, err := s.liveSources(ctx, l)
			if err != nil || !slices.Equal(current, sources) {
				return err
			}
			if err = s.bill.CheckResourceEntitlement(l.ctx(ctx), "userbots", 1); err != nil {
				if errors.Is(err, billing.ErrEntitlementExceeded) || errors.Is(err, billing.ErrSubscriptionReadOnly) {
					return nil
				}
				return err
			}
			waiting, err := s.otherReadyAccount(ctx, l.id, scanDeletedMembers, removeDeletedMembers)
			if err != nil || waiting {
				return err
			}
			maintenance = time.Now().Add(liveMaintenanceInterval)
		}
		delay, err := s.liveAccountDelay(ctx, l)
		if err != nil {
			return err
		}
		if delay <= 0 {
			var worked bool
			start, worked, err = s.readyWork(ctx, l, access, api, start)
			if err != nil {
				return err
			}
			if worked {
				continue
			}
			delay = 500 * time.Millisecond
		}
		timer := time.NewTimer(min(delay, time.Until(maintenance)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-wake:
		case <-timer.C:
		}
		timer.Stop()
	}
	return ctx.Err()
}

func (s *Store) liveAccountDelay(ctx context.Context, l lease) (time.Duration, error) {
	var wait int64
	err := s.db.Raw().QueryRowContext(ctx, "SELECT a.next_ms-("+s.clockSQL()+") FROM tenant_userbots a WHERE a.tenant_id=? AND "+s.fenceWhere(),
		l.args()...).Scan(&wait)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrLease
	}
	return time.Duration(wait) * time.Millisecond, err
}

func (s *Store) otherReadyAccount(ctx context.Context, account string, scanDeletedMembers, removeDeletedMembers bool) (bool, error) {
	// Platform scheduling reads an existence flag and keeps the existing
	// tenant, account status and owner predicates from take.
	var pending bool
	clock := s.clockSQL()
	//nolint:tenantsql // Platform scheduling checks only whether an eligible account is waiting.
	err := s.db.Raw().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tenant_userbots a WHERE a.id<>? AND a.next_ms<=`+
		clock+" AND a.lease_until<="+clock+" AND "+s.eligible(true, scanDeletedMembers, removeDeletedMembers)+")", account).Scan(&pending)
	return pending, err
}

// SourceHints coalesces channel positions for the authorized sources.
type SourceHints struct {
	mu      sync.Mutex
	sources map[int64]bool
	pending map[int64]int64
	ready   chan struct{}
}

func NewSourceHints(chats []int64) *SourceHints {
	h := &SourceHints{sources: make(map[int64]bool, len(chats)), pending: make(map[int64]int64), ready: make(chan struct{}, 1)}
	for _, chat := range chats {
		h.sources[chat] = true
	}
	return h
}

func (h *SourceHints) Ready() <-chan struct{} { return h.ready }

func (h *SourceHints) Add(changes map[int64]int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	changed := false
	if _, reset := changes[0]; reset {
		for chat := range h.sources {
			h.pending[chat] = 0
			changed = true
		}
	}
	for chat, pts := range changes {
		if (h.sources != nil && !h.sources[chat]) || chat == 0 || pts < 0 {
			continue
		}
		previous, exists := h.pending[chat]
		if !exists || (previous != 0 && (pts == 0 || pts > previous)) {
			h.pending[chat] = pts
			changed = true
		}
	}
	if changed {
		select {
		case h.ready <- struct{}{}:
		default:
		}
	}
}

func (h *SourceHints) Take() map[int64]int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pending) == 0 {
		return nil
	}
	result := maps.Clone(h.pending)
	clear(h.pending)
	return result
}
