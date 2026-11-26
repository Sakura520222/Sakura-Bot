// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type sourceChangesFixture struct {
	requested []int64
	channels  []int64
	delta     mtproto.ChannelChanges
	snapshot  func(int64, []int64) (mtproto.ChannelSnapshot, error)
}

func (*sourceChangesFixture) SelfID() int64     { return 81 }
func (*sourceChangesFixture) IsConnected() bool { return true }
func (f *sourceChangesFixture) FetchChannelChanges(_ context.Context, chat int64, _ string, pts int64) (mtproto.ChannelChanges, error) {
	f.requested = append(f.requested, pts)
	f.channels = append(f.channels, chat)
	return f.delta, nil
}
func (f *sourceChangesFixture) FetchChannelSnapshot(_ context.Context, chat int64, _ string, ids []int64) (mtproto.ChannelSnapshot, error) {
	f.channels = append(f.channels, chat)
	if f.snapshot == nil {
		return mtproto.ChannelSnapshot{}, errors.New("unexpected history read")
	}
	return f.snapshot(chat, ids)
}

type targetMessageFixture func(int64, int64) (*mtproto.IncomingMessage, error)

func (targetMessageFixture) SelfID() int64     { return 81 }
func (targetMessageFixture) IsConnected() bool { return true }
func (f targetMessageFixture) FetchChannelMessage(_ context.Context, chat int64, _ string, message int64) (*mtproto.IncomingMessage, error) {
	return f(chat, message)
}

func TestSQLiteChannelReconciliation(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "reconcile.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA foreign_keys=ON;" + sqliteSchema); err != nil {
		t.Fatal(err)
	}
	exerciseReconciliation(t, db, database.DialectSQLite)
}

func TestMySQLChannelReconciliation(t *testing.T) { withMySQLIngress(t, exerciseReconciliation) }

func exerciseReconciliation(t *testing.T, db *sql.DB, dialect database.Dialect) {
	const src, dst = int64(-1001234567890), int64(-1001234567891)
	albumRequests := make(chan []int64, 2)
	edits := make(chan string, 2)
	var protected atomic.Bool
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Chat int64   `json:"chat_id"`
			ID   int64   `json:"message_id"`
			IDs  []int64 `json:"message_ids"`
			Text string  `json:"text"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		switch req.URL.Path {
		case "/bot81:test/getChat":
			fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"type":"channel","has_protected_content":%t}}`, body.Chat, protected.Load())
		case "/bot81:test/getChatMember":
			fmt.Fprint(w, `{"ok":true,"result":{"status":"administrator","user":{"id":81,"is_bot":true},"can_post_messages":true}}`)
		case "/bot81:test/copyMessages":
			albumRequests <- body.IDs
			if body.Chat != dst {
				t.Error("copied to another channel")
			}
			fmt.Fprint(w, `{"ok":true,"result":[{"message_id":1030},{"message_id":1031}]}`)
		case "/bot81:test/copyMessage":
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, 1000+body.ID)
		case "/bot81:test/editMessageText":
			edits <- body.Text
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, body.ID)
		case "/bot81:test/deleteMessage":
			deletes.Add(1)
			if body.Chat != dst || body.ID != 1040 && body.ID != 1047 {
				t.Error("deleted an unrelated message")
			}
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		default:
			t.Errorf("unexpected method %s", req.URL.Path)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if err := os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=81:test\nTELEGRAM_WEBHOOK_SECRET=test-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	platform := database.NewPlatformDB(db)
	cfg := config.New(env, filepath.Join(dir, "config.json"))
	r, err := NewMain(cfg, platform, dialect, tg.NewDirectBotAPI(tg.WithDirectBaseURL(server.URL)), nil)
	if err != nil {
		t.Fatal(err)
	}
	store := distribution.New(platform, dialect, func(context.Context, *database.TenantTx) error { return nil })
	r.distribution = store
	clock := time.Now()
	r.now = func() time.Time { return clock }
	tenantRow, community, err := r.repo.CreateTenant(t.Context(), "reconciliation", "Distribution", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: tenantRow.ID, CommunityID: community.ID, ActorID: "admin"})
	bind := func(chat int64) *tenant.ManagedChat {
		t.Helper()
		ch, err := r.repo.BindManagedChat(ctx, community.ID, chat, tenant.ChatTypeChannel, "fixture", "")
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	source, target := bind(src), bind(dst)
	rule, err := store.Save(ctx, community.ID, distribution.Rule{Source: source.ID, Target: target.ID, Mode: "copy", Edits: true, Delete: "delete", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	do := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	due := func() {
		do("UPDATE forward_reconciliation SET due_at=0 WHERE tenant_id=? AND rule_id=? AND side='source'", tenantRow.ID, rule.ID)
	}
	position := func(want int, status string) {
		t.Helper()
		var pts int
		var state string
		if err := db.QueryRow("SELECT pts,status FROM forward_reconciliation WHERE tenant_id=? AND rule_id=? AND side='source'", tenantRow.ID, rule.ID).Scan(&pts, &state); err != nil || pts != want || state != status {
			t.Fatalf("checkpoint = %d %s, error %v; want %d %s", pts, state, err, want, status)
		}
	}
	next := func(pts int64) distribution.ReconciliationWork {
		t.Helper()
		w, err := store.ClaimReconciliation(t.Context(), 81, distribution.ReconcileSource)
		if err != nil || w == nil || w.PTS != pts {
			t.Fatalf("invalid claim at %d: %+v %v", pts, w, err)
		}
		return *w
	}
	read := new(sourceChangesFixture)
	step := func(delta mtproto.ChannelChanges) {
		t.Helper()
		due()
		read.delta = delta
		if _, err := r.reconcileDistribution(t.Context(), read, distribution.ReconcileSource); err != nil {
			t.Fatal(err)
		}
	}
	step(mtproto.ChannelChanges{PTS: 100, Final: true, RetryAfter: 3 * time.Minute})
	position(100, distribution.ReconciliationCurrent)
	if !slices.Equal(read.requested, []int64{0}) {
		t.Fatal("baseline replayed historical messages")
	}
	if err := store.ScheduleReconciliation(ctx, community.ID, rule.ID); err != nil {
		t.Fatal(err)
	}
	var scheduled, earliest int64
	if err := db.QueryRow("SELECT due_at,earliest_at FROM forward_reconciliation WHERE tenant_id=? AND rule_id=? AND side='source'", tenantRow.ID, rule.ID).Scan(&scheduled, &earliest); err != nil || scheduled != earliest {
		t.Fatalf("manual check ignored the Telegram wait: %d %d %v", scheduled, earliest, err)
	}
	other := tenant.WithContext(t.Context(), tenant.Context{TenantID: "other", ActorID: "another"})
	if err := store.ScheduleReconciliation(other, community.ID, rule.ID); !errors.Is(err, distribution.ErrMissing) {
		t.Fatalf("cross-tenant schedule: %v", err)
	}
	due()
	w := next(100)
	if again, err := store.ClaimReconciliation(t.Context(), 81, distribution.ReconcileSource); err != nil || again != nil {
		t.Fatalf("lease admitted a second reader: %+v %v", again, err)
	}
	published := rule.Since + 1
	photo := func(id, pts int64) distribution.ReconciliationChange {
		return distribution.ReconciliationChange{Content: distribution.Content{
			ID: id, Published: published, Changed: published, Kind: "photo", Album: "group",
			Media: distribution.Media{File: fmt.Sprint(id), Unique: fmt.Sprint(id)}, SourcePTS: pts,
		}}
	}
	preRule := distribution.ReconciliationChange{Content: distribution.Content{
		ID: 1, Published: rule.Since - 1, Changed: rule.Since - 1, Kind: "text", Text: "historic", SourcePTS: 105,
	}}
	if err := store.FinishReconciliation(ctx, w, distribution.ReconciliationResult{
		State: distribution.ReconciliationPaging, PTS: 101, Changes: []distribution.ReconciliationChange{preRule, photo(30, 105)},
	}); err != nil {
		t.Fatal(err)
	}
	do("UPDATE forward_message_mappings SET due_at=0 WHERE tenant_id=? AND rule_id=?", tenantRow.ID, rule.ID)
	if ok, err := r.ProcessDistribution(t.Context()); err != nil || ok {
		t.Fatalf("sent half a recovered album: %v %v", ok, err)
	}
	due()
	w = next(101)
	if err := store.FinishReconciliation(ctx, w, distribution.ReconciliationResult{
		State: distribution.ReconciliationCurrent, PTS: 102, Changes: []distribution.ReconciliationChange{photo(31, 105)},
	}); err != nil {
		t.Fatal(err)
	}
	process := func() {
		t.Helper()
		clock = clock.Add(4 * time.Second)
		do("UPDATE forward_message_mappings SET due_at=0 WHERE tenant_id=? AND rule_id=?", tenantRow.ID, rule.ID)
		if ok, err := r.ProcessDistribution(t.Context()); err != nil || !ok {
			t.Fatalf("could not deliver replay: %v %v", ok, err)
		}
	}
	process()
	if len(albumRequests) != 1 || !slices.Equal(<-albumRequests, []int64{30, 31}) {
		t.Fatal("incorrect recovered album membership")
	}

	initial := distribution.Content{ID: 40, Published: published, Changed: published + 1, Kind: "text", Text: "old same-second version"}
	if err := store.Observe(ctx, *source, 81, 75, initial, false); err != nil {
		t.Fatal(err)
	}
	process()
	edit := time.Unix(initial.Changed, 0)
	step(mtproto.ChannelChanges{PTS: 103, SnapshotPTS: 106, Final: true, Messages: []*mtproto.IncomingMessage{{
		ChatID: src, ID: 40, IsBroadcast: true, Text: "current same-second version", Date: time.Unix(published, 0), EditDate: &edit,
	}}})
	if err := store.Observe(ctx, *source, 81, 500, initial, false); err != nil {
		t.Fatal(err)
	}
	process()
	if len(edits) != 1 || <-edits != "current same-second version" {
		t.Fatal("earlier passive event overrode the current snapshot")
	}
	step(mtproto.ChannelChanges{PTS: 104, Final: true, Deleted: []int{40}})
	process()
	maps, err := store.Mappings(ctx, community.ID, rule.ID)
	if err != nil || len(maps) != 3 {
		t.Fatalf("unexpected mappings after replay: %+v %v", maps, err)
	}
	for _, m := range maps {
		if m.SourceID == 40 && (!m.Deleted || m.Status != "removed" || deletes.Load() != 1) {
			t.Fatalf("recovered delete did not reach the target: %+v", m)
		}
	}
	step(mtproto.ChannelChanges{HistoryGap: true})
	position(104, distribution.ReconciliationGap)
	rules, err := store.List(ctx, community.ID)
	if err != nil || len(rules) != 1 || rules[0].Reconciliation == nil || rules[0].Reconciliation.State != distribution.ReconciliationGap {
		t.Fatalf("history gap not visible in rule list: %+v %v", rules, err)
	}
	protected.Store(true)
	calls := len(read.requested)
	step(mtproto.ChannelChanges{PTS: 110, Final: true})
	position(104, distribution.ReconciliationProtected)
	if len(read.requested) != calls {
		t.Fatal("checked the history of a protected source")
	}
	due()
	w = next(104)
	if err := store.FinishReconciliation(ctx, w, distribution.ReconciliationResult{
		State: distribution.ReconciliationCurrent, PTS: 105, Changes: []distribution.ReconciliationChange{photo(41, 106), {}},
	}); !errors.Is(err, distribution.ErrConflict) {
		t.Fatalf("bad page commit: %v", err)
	}
	position(104, distribution.ReconciliationProtected)
	if rows, e := store.Mappings(ctx, community.ID, rule.ID); e != nil || len(rows) != 3 {
		t.Fatalf("mappings from failed page were not rolled back: %+v %v", rows, e)
	}
	rule.Enabled = false
	rule, err = store.Save(ctx, community.ID, rule)
	if err != nil {
		t.Fatal(err)
	}
	rule.Enabled = true
	rule, err = store.Save(ctx, community.ID, rule)
	if err != nil {
		t.Fatal(err)
	}
	published = rule.Since + 1
	_ = next(0)
	if err := store.FinishReconciliation(ctx, w, distribution.ReconciliationResult{State: distribution.ReconciliationCurrent, PTS: 110}); err != nil {
		t.Fatal(err)
	}
	position(0, "")

	protected.Store(false)
	targetStep := func(delta mtproto.ChannelChanges) {
		t.Helper()
		do("UPDATE forward_reconciliation SET due_at=0 WHERE tenant_id=? AND rule_id=? AND side='target'", tenantRow.ID, rule.ID)
		read.delta = delta
		if _, err := r.reconcileDistribution(t.Context(), read, distribution.ReconcileTarget); err != nil {
			t.Fatal(err)
		}
		if last := read.channels[len(read.channels)-1]; last != dst {
			t.Fatalf("target reconciliation read %d", last)
		}
	}
	targetPosition := func(want int64, status string) {
		t.Helper()
		var pts int64
		var state string
		if err := db.QueryRow("SELECT pts,status FROM forward_reconciliation WHERE tenant_id=? AND rule_id=? AND side='target'", tenantRow.ID, rule.ID).Scan(&pts, &state); err != nil || pts != want || state != status {
			t.Fatalf("target checkpoint = %d %s, error %v; want %d %s", pts, state, err, want, status)
		}
	}
	checkMapping := func(srcID int64, status, reason string) {
		t.Helper()
		rows, err := store.Mappings(ctx, community.ID, rule.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range rows {
			if m.SourceID == srcID {
				if m.Status != status || m.Reason != reason {
					t.Fatalf("mapping %d status = %s %s; want %s %s", srcID, m.Status, m.Reason, status, reason)
				}
				return
			}
		}
		t.Fatalf("missing source mapping %d", srcID)
	}
	targetStep(mtproto.ChannelChanges{PTS: 200, Final: true})
	targetStep(mtproto.ChannelChanges{PTS: 201, Final: true, Deleted: []int{1030}})
	targetPosition(201, distribution.ReconciliationCurrent)
	checkMapping(30, "conflict", distribution.TargetRemoved)
	targetStep(mtproto.ChannelChanges{HistoryGap: true})
	targetPosition(201, distribution.ReconciliationGap)
	position(0, "")

	observePost := func(id, update int64, text string) {
		t.Helper()
		if err := store.Observe(ctx, *source, 81, update, distribution.Content{
			ID: id, Published: published, Changed: published + update, Text: text, Kind: "text",
		}, false); err != nil {
			t.Fatal(err)
		}
		process()
	}
	observed := &mtproto.IncomingMessage{ChatID: dst, IsBroadcast: true, Date: time.Unix(published, 0)}
	var readError error
	r.UseDistributionTargetReader(targetMessageFixture(func(chat, message int64) (*mtproto.IncomingMessage, error) {
		if chat != dst {
			t.Errorf("target guard read %d", chat)
		}
		if observed != nil && int64(observed.ID) != message {
			t.Errorf("target guard read message %d instead of %d", message, observed.ID)
		}
		return observed, readError
	}))
	observePost(42, 700, "initial")
	observed.ID, observed.Text = 1042, "operator edit"
	observePost(42, 701, "new source")
	checkMapping(42, "conflict", distribution.TargetChanged)
	if len(edits) != 0 {
		t.Fatal("overwrote the offline operator edit")
	}

	observePost(43, 710, "post to keep unmapped after a manual delete")
	observed = nil
	if err := store.EnqueueDeleted(ctx, *source, 81, []int64{43}); err != nil {
		t.Fatal(err)
	}
	process()
	checkMapping(43, "conflict", distribution.TargetRemoved)
	if deletes.Load() != 1 {
		t.Fatal("issued another delete for a manually removed target")
	}

	observePost(44, 720, "before our edit")
	observed = &mtproto.IncomingMessage{ChatID: dst, ID: 1044, IsBroadcast: true, Date: time.Unix(published, 0), Text: "before our edit"}
	readError = errors.New("synthetic transient read failure")
	observePost(44, 721, "after our edit")
	checkMapping(44, "pending", "target_unavailable")
	if len(edits) != 0 {
		t.Fatal("issued a write while the target was unavailable")
	}
	readError = nil
	do("UPDATE forward_reconciliation SET due_at=0 WHERE tenant_id=? AND rule_id=? AND side='target'", tenantRow.ID, rule.ID)
	targetWork, err := store.ClaimReconciliation(t.Context(), 81, distribution.ReconcileTarget)
	if err != nil || targetWork == nil || targetWork.PTS != 201 {
		t.Fatalf("claim target page before successful edit: %+v %v", targetWork, err)
	}
	process()
	if len(edits) != 1 || <-edits != "after our edit" {
		t.Fatal("did not write the verified unchanged target")
	}
	if err := store.FinishReconciliation(ctx, *targetWork, distribution.ReconciliationResult{
		State: distribution.ReconciliationCurrent, PTS: 202, Changes: []distribution.ReconciliationChange{{
			Content: distribution.Content{ID: 1044, Text: "before our edit", Kind: "text", SourcePTS: 202},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	checkMapping(44, "sent", "")
	targetPosition(201, distribution.ReconciliationUnavailable)
	observed.Text = "after our edit"
	targetStep(mtproto.ChannelChanges{PTS: 202, SnapshotPTS: 202, Final: true, Messages: []*mtproto.IncomingMessage{observed}})
	targetPosition(202, distribution.ReconciliationCurrent)

	if err := store.EnqueueDeleted(ctx, *target, 81, []int64{1044}); err != nil {
		t.Fatal(err)
	}
	checkMapping(44, "conflict", distribution.TargetRemoved)

	observePost(45, 729, "target history to check")
	do("UPDATE forward_message_mappings SET target_applied_at=0 WHERE tenant_id=? AND rule_id=?", tenantRow.ID, rule.ID)
	targetStep(mtproto.ChannelChanges{HistoryGap: true, GapAnchor: &mtproto.ChannelHistoryAnchor{PTS: 250, TopMessageID: 1100}})
	targetPosition(202, distribution.ReconciliationBackfill)
	targetReads := 0
	read.snapshot = func(chat int64, ids []int64) (mtproto.ChannelSnapshot, error) {
		targetReads++
		if chat != dst || !slices.Equal(ids, []int64{1045, 1031}) {
			t.Fatalf("target history included unmapped messages: %d %v", chat, ids)
		}
		return mtproto.ChannelSnapshot{PTS: 251, Missing: ids}, nil
	}
	targetStep(mtproto.ChannelChanges{})
	checkMapping(31, "conflict", distribution.TargetHistoryUnavailable)
	checkMapping(45, "conflict", distribution.TargetHistoryUnavailable)
	targetPosition(202, distribution.ReconciliationBackfill)
	targetStep(mtproto.ChannelChanges{})
	targetPosition(250, distribution.ReconciliationPaging)
	targetStep(mtproto.ChannelChanges{PTS: 251, Final: true})
	targetPosition(251, distribution.ReconciliationCurrent)
	position(0, "")
	if targetReads != 1 || deletes.Load() != 1 {
		t.Fatalf("target history reads or delete calls = %d %d", targetReads, deletes.Load())
	}

	do("UPDATE forward_reconciliation SET lease_id='',lease_until=0 WHERE tenant_id=? AND rule_id=? AND side='source'", tenantRow.ID, rule.ID)
	step(mtproto.ChannelChanges{PTS: 300, Final: true})
	observePost(46, 730, "unavailable source with a destination")
	observePost(47, 731, "deleted after the anchor")
	do("UPDATE forward_message_mappings SET updated_at=1 WHERE tenant_id=? AND rule_id=? AND source_message_id IN (46,47)", tenantRow.ID, rule.ID)
	step(mtproto.ChannelChanges{HistoryGap: true, GapAnchor: &mtproto.ChannelHistoryAnchor{PTS: 500, TopMessageID: 101}})
	position(300, distribution.ReconciliationBackfill)
	var firstPage []int64
	for id := int64(101); id >= 2; id-- {
		firstPage = append(firstPage, id)
	}
	read.snapshot = func(chat int64, ids []int64) (mtproto.ChannelSnapshot, error) {
		if chat != src || !slices.Equal(ids, firstPage) {
			t.Fatalf("source history did not restart from the same cursor: %d %v", chat, ids)
		}
		return mtproto.ChannelSnapshot{PTS: 499, Missing: []int64{46}}, nil
	}
	step(mtproto.ChannelChanges{})
	position(300, distribution.ReconciliationBackfill)
	checkMapping(46, "sent", "")
	read.snapshot = func(chat int64, ids []int64) (mtproto.ChannelSnapshot, error) {
		if chat != src || !slices.Equal(ids, firstPage) {
			t.Fatalf("incorrect first source history batch: %d %v", chat, ids)
		}
		return mtproto.ChannelSnapshot{PTS: 501, Missing: []int64{46, 47, 99}, Messages: []*mtproto.IncomingMessage{{
			ChatID: src, ID: 100, IsBroadcast: true, Text: "offline discovery", Date: time.Unix(rule.Since+1, 0),
		}}}, nil
	}
	step(mtproto.ChannelChanges{})
	position(300, distribution.ReconciliationBackfill)
	checkMapping(46, "conflict", distribution.SourceHistoryUnavailable)
	checkMapping(47, "conflict", distribution.SourceHistoryUnavailable)
	checkMapping(100, "pending", "")
	var missingMappings int
	if err := db.QueryRow("SELECT COUNT(*) FROM forward_message_mappings WHERE tenant_id=? AND rule_id=? AND source_message_id=99",
		tenantRow.ID, rule.ID).Scan(&missingMappings); err != nil || missingMappings != 0 {
		t.Fatalf("recorded an unreadable unmapped source: %d %v", missingMappings, err)
	}
	do("UPDATE forward_message_mappings SET due_at=0 WHERE tenant_id=? AND rule_id=? AND source_message_id=100", tenantRow.ID, rule.ID)
	if ok, err := r.ProcessDistribution(t.Context()); err != nil || ok {
		t.Fatalf("delivered a history page before rejoining Telegram updates: %v %v", ok, err)
	}
	read.snapshot = func(chat int64, ids []int64) (mtproto.ChannelSnapshot, error) {
		if chat != src || !slices.Equal(ids, []int64{1}) {
			t.Fatalf("incorrect final source discovery batch: %d %v", chat, ids)
		}
		return mtproto.ChannelSnapshot{PTS: 501, Messages: []*mtproto.IncomingMessage{{
			ChatID: src, ID: 1, IsBroadcast: true, Text: "before the rule was enabled", Date: time.Unix(rule.Since-1, 0),
		}}}, nil
	}
	step(mtproto.ChannelChanges{})
	read.snapshot = func(chat int64, ids []int64) (mtproto.ChannelSnapshot, error) {
		if chat != src || !slices.Equal(ids, []int64{100, 47, 46, 45, 44, 42, 31, 30}) {
			t.Fatalf("incorrect source mapping sweep: %d %v", chat, ids)
		}
		return mtproto.ChannelSnapshot{PTS: 501}, nil
	}
	step(mtproto.ChannelChanges{})
	step(mtproto.ChannelChanges{})
	position(500, distribution.ReconciliationPaging)
	if deletes.Load() != 1 {
		t.Fatal("backfill deleted a destination with no source delete update")
	}
	step(mtproto.ChannelChanges{PTS: 501, Final: true, Deleted: []int{47}})
	position(501, distribution.ReconciliationCurrent)
	observed.ID, observed.Text = 1047, "deleted after the anchor"
	process()
	checkMapping(47, "removed", "")
	checkMapping(46, "conflict", distribution.SourceHistoryUnavailable)
	if deletes.Load() != 2 {
		t.Fatal("confirmed removal did not follow the rule after history recovery")
	}
	process()
	checkMapping(100, "sent", "")
	step(mtproto.ChannelChanges{HistoryGap: true, GapAnchor: &mtproto.ChannelHistoryAnchor{PTS: 600, TopMessageID: 103}})
	read.snapshot = func(chat int64, ids []int64) (mtproto.ChannelSnapshot, error) {
		if chat != src || !slices.Equal(ids, []int64{103, 102}) {
			t.Fatalf("rescanned previously covered source history: %d %v", chat, ids)
		}
		return mtproto.ChannelSnapshot{PTS: 601}, nil
	}
	step(mtproto.ChannelChanges{})
}
