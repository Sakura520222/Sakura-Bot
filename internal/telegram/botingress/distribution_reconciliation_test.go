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
	delta     mtproto.ChannelChanges
}

func (*sourceChangesFixture) SelfID() int64     { return 81 }
func (*sourceChangesFixture) IsConnected() bool { return true }
func (f *sourceChangesFixture) FetchChannelChanges(_ context.Context, _ int64, _ string, pts int64) (mtproto.ChannelChanges, error) {
	f.requested = append(f.requested, pts)
	return f.delta, nil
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
			if body.Chat != dst || body.ID != 1040 {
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
		do("UPDATE forward_reconciliation SET due_at=0 WHERE tenant_id=? AND rule_id=?", tenantRow.ID, rule.ID)
	}
	position := func(want int, status string) {
		t.Helper()
		var pts int
		var state string
		if err := db.QueryRow("SELECT pts,status FROM forward_reconciliation WHERE tenant_id=? AND rule_id=?", tenantRow.ID, rule.ID).Scan(&pts, &state); err != nil || pts != want || state != status {
			t.Fatalf("checkpoint = %d %s, error %v; want %d %s", pts, state, err, want, status)
		}
	}
	next := func(pts int64) distribution.ReconciliationWork {
		t.Helper()
		w, err := store.ClaimReconciliation(t.Context(), 81)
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
		if _, err := r.reconcileDistribution(t.Context(), read); err != nil {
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
	if err := db.QueryRow("SELECT due_at,earliest_at FROM forward_reconciliation WHERE tenant_id=? AND rule_id=?", tenantRow.ID, rule.ID).Scan(&scheduled, &earliest); err != nil || scheduled != earliest {
		t.Fatalf("manual check ignored the Telegram wait: %d %d %v", scheduled, earliest, err)
	}
	other := tenant.WithContext(t.Context(), tenant.Context{TenantID: "other", ActorID: "another"})
	if err := store.ScheduleReconciliation(other, community.ID, rule.ID); !errors.Is(err, distribution.ErrMissing) {
		t.Fatalf("cross-tenant schedule: %v", err)
	}
	due()
	w := next(100)
	if again, err := store.ClaimReconciliation(t.Context(), 81); err != nil || again != nil {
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
	_ = next(0)
	if err := store.FinishReconciliation(ctx, w, distribution.ReconciliationResult{State: distribution.ReconciliationCurrent, PTS: 110}); err != nil {
		t.Fatal(err)
	}
	position(0, "")
}
