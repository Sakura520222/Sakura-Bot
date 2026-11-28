// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package userbotpool

import (
	"context"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

const connectionProbeInterval = 15 * time.Second

func (s *Store) recordConnection(ctx context.Context, l lease, online bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if online {
		_ = s.update(ctx, l, "online_fence=?,online_until="+s.clockSQL()+"+?", l.key, leaseTTL.Milliseconds())
	} else {
		_ = s.update(ctx, l, "online_fence='',online_until=0")
	}
}

// observeConnection starts after the transport has verified the account identity.
// Renew the signal while gotd reports the transport ready.
func (a Access) observeConnection(ctx context.Context, ready func() bool) func() {
	if a.online == nil {
		return func() {}
	}
	a.online(ctx, ready())
	child, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(connectionProbeInterval)
		defer t.Stop()
		for {
			select {
			case <-child.Done():
				return
			case <-t.C:
				a.online(child, ready())
			}
		}
	}()
	return func() {
		cancel()
		<-done
		a.online(context.WithoutCancel(ctx), false)
	}
}

// PlatformOnlineCounts reports authorized hosted accounts and active verified connections.
func PlatformOnlineCounts(ctx context.Context, db *database.PlatformDB) (ready, online int64, err error) {
	const clock = "CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)"
	//nolint:tenantsql // The authenticated platform scrape receives counts only.
	err = db.Raw().QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(a.online_fence<>'' AND a.online_fence=a.fence
		AND a.online_until>`+clock+` AND a.lease_until>`+clock+`),0)
		FROM tenant_userbots a WHERE a.state='ready' AND a.session_box IS NOT NULL AND `+tenantActive+" AND "+ownerEligible).
		Scan(&ready, &online)
	return
}
