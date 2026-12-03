// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/gotd/td/tg"
)

type liveFixtureControl struct {
	rules []string
	emit  func(map[int64]int64)
	stop  context.CancelFunc
}

type liveFixture struct {
	mockTransport
	control chan liveFixtureControl
	read    func(context.Context, Access, distribution.ReconciliationWork, Peer) (forwardPage, error)
}

func (f liveFixture) RunForwardingUpdates(ctx context.Context, access Access, rules []string, wake func(map[int64]int64), run func(context.Context, Transport) error) ([]byte, error) {
	live, stop := context.WithCancel(ctx)
	defer stop()
	f.control <- liveFixtureControl{rules: rules, emit: wake, stop: stop}
	err := run(live, f)
	if errors.Is(err, context.Canceled) && ctx.Err() == nil {
		err = nil
	}
	return access.Session, err
}

func (f liveFixture) ReadForwarding(ctx context.Context, a Access, w distribution.ReconciliationWork, p Peer, _ replayForwarding) (forwardPage, error) {
	return f.read(ctx, a, w, p)
}

func exerciseLiveForwarding(t *testing.T, db *sql.DB, store, standby *Store, owner context.Context, community, account string, target tenant.ManagedChat, session string) {
	t.Helper()
	const rawChannel int64 = 1234567951
	chat := mtproto.ChannelMarkedID(rawChannel)
	tid, err := tenant.RequireTenantID(owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE tenant_userbots SET next_ms=0 WHERE tenant_id=? AND id=?`, tid, account); err != nil {
		t.Fatal(err)
	}
	dist := distribution.New(database.NewPlatformDB(db), database.DialectMySQL, func(context.Context, *database.TenantTx) error { return nil })
	source := distribution.ExternalSource{ChatID: chat, Username: "livefixture", Title: "Live source", UserBot: account}
	rule, err := dist.Save(owner, community, distribution.Rule{External: &source, Target: target.ID, Mode: "copy", Delete: "delete", Edits: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	seed, err := dist.ClaimUserBotReconciliation(owner, store.senderBotID, account)
	if err != nil || seed == nil || seed.Rule.ID != rule.ID {
		t.Fatalf("initial live checkpoint %v %v", seed, err)
	}
	if err := dist.FinishCollected(owner, *seed, distribution.ReconciliationResult{State: distribution.ReconciliationCurrent, PTS: 100, Delay: time.Hour},
		func(context.Context, *database.TenantTx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var leaseMu sync.Mutex
	var active lease
	content := func(id, pts int64, text string) distribution.ReconciliationChange {
		return distribution.ReconciliationChange{Content: distribution.Content{ID: id, Published: rule.Since + 1, Changed: rule.Since + pts, Kind: "text", Text: text, SourcePTS: pts}}
	}
	fixture := liveFixture{control: make(chan liveFixtureControl, 1), read: func(ctx context.Context, a Access, w distribution.ReconciliationWork, _ Peer) (forwardPage, error) {
		if string(a.Session) != session || a.Expected != 1001 || w.Rule.SourceChat != chat || w.Rule.ID != rule.ID {
			return forwardPage{}, fmt.Errorf("live read crossed account or source scope")
		}
		if err := a.Guard(ctx); err != nil {
			return forwardPage{}, err
		}
		page := forwardPage{next: a.Session, peer: Peer{ID: rawChannel, Hash: 2802}, name: source.Username}
		page.result = distribution.ReconciliationResult{State: distribution.ReconciliationCurrent, Delay: time.Hour}
		switch call := calls.Add(1); call {
		case 1:
			if w.PTS != 100 {
				return forwardPage{}, fmt.Errorf("subscription replaced the initial cursor: %d", w.PTS)
			}
			page.result.PTS = 101
			page.result.Changes = []distribution.ReconciliationChange{content(11, 101, "before edit"), content(12, 101, "to delete")}
		case 2:
			if w.PTS != 101 {
				return forwardPage{}, fmt.Errorf("push replaced the committed cursor: %d", w.PTS)
			}
			// Commit one more hint while the current Telegram request is outstanding.
			leaseMu.Lock()
			defer leaseMu.Unlock()
			if err := dist.WakeUserBotSources(active.ctx(ctx), account, store.senderBotID, map[int64]int64{chat: 105},
				func(c context.Context, tx *database.TenantTx) error { return store.guardAccountLease(c, tx, active) }); err != nil {
				return forwardPage{}, err
			}
			page.result.PTS = 104
			page.result.Changes = []distribution.ReconciliationChange{content(11, 104, "after edit"), content(13, 104, "new post"),
				{Content: distribution.Content{ID: 12}, Deleted: true}}
		case 3:
			if w.PTS != 104 {
				return forwardPage{}, fmt.Errorf("in-flight wake lost the prior result: %d", w.PTS)
			}
			page.result.PTS, page.result.Earliest = 105, time.Hour
		default:
			return forwardPage{}, fmt.Errorf("unexpected live read %d", call)
		}
		return page, nil
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		worked, err := store.Step(ctx, fixture)
		if err == nil && !worked {
			err = errors.New("idle authorized source was not selected for a live session")
		}
		done <- err
	}()
	var control liveFixtureControl
	select {
	case control = <-fixture.control:
	case err := <-done:
		t.Fatalf("live worker stopped early: %v", err)
	case <-ctx.Done():
		t.Fatal("live session never opened")
	}
	defer control.stop()
	if !slices.Equal(control.rules, []string{rule.ID}) {
		t.Fatalf("short poll registration = %v", control.rules)
	}
	leaseMu.Lock()
	active = lease{tid: tid, id: account, kind: "ready"}
	err = db.QueryRow(`SELECT generation,fence FROM tenant_userbots WHERE tenant_id=? AND id=?`, tid, account).Scan(&active.generation, &active.key)
	leaseMu.Unlock()
	if err != nil || active.key == "" {
		t.Fatalf("live lease missing %v", err)
	}
	if _, ok, err := standby.take(ctx, true, false, false); err != nil || ok {
		t.Fatalf("another worker acquired a concurrently live account: %v", err)
	}
	var pts, revision, due, earliest int64
	read := func() {
		t.Helper()
		if err := db.QueryRow(`SELECT pts,wake_revision,due_at,earliest_at FROM forward_reconciliation WHERE rule_id=? AND side='source'`, rule.ID).
			Scan(&pts, &revision, &due, &earliest); err != nil {
			t.Fatal(err)
		}
	}
	waitFor := func(ready func() bool) {
		t.Helper()
		for ctx.Err() == nil {
			read()
			if ready() {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("live checkpoint stuck at pts=%d wake=%d due=%d earliest=%d calls=%d", pts, revision, due, earliest, calls.Load())
	}
	waitFor(func() bool { return pts == 101 })
	stale := active
	stale.key = "retired-lease"
	if err := dist.WakeUserBotSources(owner, account, store.senderBotID, map[int64]int64{chat: 200}, func(c context.Context, tx *database.TenantTx) error {
		return store.guardAccountLease(c, tx, stale)
	}); !errors.Is(err, ErrLease) {
		t.Fatalf("expired account signalled a live source: %v", err)
	}
	// The next ordinary poll was an hour away. A signed update wakes the same
	// cursor path immediately, while unrelated channels are discarded.
	control.emit(channelUpdateHints(&tg.UpdatesCombined{Updates: []tg.UpdateClass{
		&tg.UpdateEditChannelMessage{Pts: 103, Message: &tg.Message{ID: 11, PeerID: &tg.PeerChannel{ChannelID: rawChannel}}},
		&tg.UpdateDeleteChannelMessages{Pts: 104, ChannelID: rawChannel, Messages: []int{12}},
		&tg.UpdateDeleteChannelMessages{Pts: 250, ChannelID: rawChannel + 99},
	}}))
	waitFor(func() bool { return pts == 105 })
	rows, err := dist.Mappings(owner, community, rule.ID)
	if err != nil || len(rows) != 3 || calls.Load() != 3 {
		t.Fatalf("invalid realtime forwarding reconciliation: %+v %v", rows, err)
	}
	seen := make(map[int64]distribution.Mapping, len(rows))
	for _, row := range rows {
		seen[row.SourceID] = row
	}
	if seen[11].Desired.Text != "after edit" || seen[12].Status != "removed" || seen[13].Desired.Text != "new post" {
		t.Fatalf("push-triggered edit, deletion or new post missing: %+v", seen)
	}
	priorRevision := revision
	control.emit(map[int64]int64{chat: 106})
	waitFor(func() bool { return revision > priorRevision })
	if due < earliest || earliest <= time.Now().UnixMilli() || calls.Load() != 3 {
		t.Fatal("push bypassed the saved RPC wait")
	}
	control.stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("live worker failed to release its lease")
	}
	archive, err := store.StartHistory(owner, account, community, target.ID, 1, 5, true, "")
	if err != nil {
		t.Fatal(err)
	}
	var plan string
	if err = db.QueryRow(`SELECT plan_code FROM tenant_subscriptions WHERE tenant_id=?`, tid).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE tenant_subscriptions SET plan_code='free' WHERE tenant_id=?`, tid); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := db.Exec(`UPDATE tenant_subscriptions SET plan_code=? WHERE tenant_id=?`, plan, tid); err != nil {
			t.Error(err)
		}
	}()
	if _, err = db.Exec(`UPDATE tenant_userbots SET next_ms=0 WHERE tenant_id=? AND id=?`, tid, account); err != nil {
		t.Fatal(err)
	}
	if worked, err := store.Step(ctx, fixture); !worked || err != nil {
		t.Fatalf("ordinary archive entitlement check was skipped: %v %v", worked, err)
	}
	var state, reason string
	if err = db.QueryRow(`SELECT state,last_error FROM userbot_history_jobs WHERE tenant_id=? AND id=?`, tid, archive).Scan(&state, &reason); err != nil ||
		state != "failed" || reason != "plan_limit" {
		t.Fatalf("archive retained a stale queued status after plan withdrawal: %s %s %v", state, reason, err)
	}
	if err := dist.Remove(owner, community, rule.ID, rule.Revision); err != nil {
		t.Fatal(err)
	}
}
