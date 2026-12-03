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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

const distributionSchema = `
 CREATE TABLE forward_smart_policies(rule_id TEXT PRIMARY KEY,tenant_id TEXT,policy_json TEXT);
 CREATE TABLE forward_smart_versions(billing_key TEXT PRIMARY KEY,tenant_id TEXT,rule_id TEXT,mapping_id TEXT,policy_hash TEXT,utc_day INTEGER,state TEXT,output_text TEXT);
 CREATE TABLE external_source_chats(id TEXT PRIMARY KEY,tenant_id TEXT NOT NULL,community_id TEXT NOT NULL,telegram_chat_id INTEGER,username TEXT,source_ref TEXT,title TEXT DEFAULT '',UNIQUE(tenant_id,community_id,source_ref));
 CREATE TABLE forwarding_rules(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,source_asset TEXT REFERENCES managed_chats(id) ON DELETE CASCADE,external_source TEXT,source_userbot TEXT,source_edge TEXT,target_asset TEXT REFERENCES managed_chats(id) ON DELETE CASCADE,mode TEXT,sync_edits BOOLEAN,delete_policy TEXT,enabled BOOLEAN,enabled_since INTEGER,revision INTEGER,created_by TEXT,updated_by TEXT,filters_json TEXT,replaced_by TEXT NOT NULL DEFAULT '',mutation_tail INTEGER NOT NULL DEFAULT 0,UNIQUE(tenant_id,community_id,source_asset,target_asset,replaced_by));
 CREATE TABLE forward_message_mappings(id TEXT PRIMARY KEY,tenant_id TEXT,community_id TEXT,rule_id TEXT REFERENCES forwarding_rules(id) ON DELETE CASCADE,source_chat_id INTEGER,source_message_id INTEGER,source_grouped_id TEXT,target_chat_id INTEGER,target_message_id INTEGER DEFAULT 0,bot_id INTEGER,source_time INTEGER,source_update INTEGER,source_pts INTEGER NOT NULL DEFAULT 0,source_deleted BOOLEAN,desired_json TEXT,applied_json TEXT,applied_hash TEXT DEFAULT '',target_applied_at INTEGER NOT NULL DEFAULT 0,media_pending BOOLEAN NOT NULL DEFAULT FALSE,media_asset TEXT NOT NULL DEFAULT '',source_hash TEXT NOT NULL DEFAULT '',review_id TEXT NOT NULL DEFAULT '',sync_status TEXT,reason_code TEXT,attempts INTEGER DEFAULT 0,due_at INTEGER,lease_id TEXT DEFAULT '',updated_at INTEGER,mutation_seq INTEGER NOT NULL DEFAULT 0,UNIQUE(tenant_id,rule_id,source_message_id));
 CREATE TABLE forward_delivery_reviews(id TEXT PRIMARY KEY,tenant_id TEXT NOT NULL,community_id TEXT NOT NULL,rule_id TEXT NOT NULL REFERENCES forwarding_rules(id) ON DELETE CASCADE,rule_revision INTEGER NOT NULL,delivery_hash TEXT NOT NULL,state TEXT NOT NULL,item_count INTEGER NOT NULL,preview_json TEXT NOT NULL,created_at INTEGER NOT NULL,decided_at INTEGER NOT NULL DEFAULT 0,reviewer_id TEXT NOT NULL DEFAULT '');
CREATE TABLE forward_reconciliation(rule_id TEXT NOT NULL REFERENCES forwarding_rules(id) ON DELETE CASCADE,tenant_id TEXT,community_id TEXT,bot_id INTEGER,pts INTEGER DEFAULT 0,status TEXT DEFAULT '',checked_at INTEGER DEFAULT 0,due_at INTEGER DEFAULT 0,earliest_at INTEGER DEFAULT 0,lease_id TEXT DEFAULT '',lease_until INTEGER DEFAULT 0,side TEXT NOT NULL DEFAULT 'source',backfill_pts INTEGER NOT NULL DEFAULT 0,backfill_top_id INTEGER NOT NULL DEFAULT 0,backfill_before_id INTEGER NOT NULL DEFAULT 0,backfill_through_id INTEGER NOT NULL DEFAULT 0,backfill_mappings BOOLEAN NOT NULL DEFAULT FALSE,wake_revision INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(rule_id,side));
`

func TestSQLiteDistribution(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "dist.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA foreign_keys=ON;" + sqliteSchema); err != nil {
		t.Fatal(err)
	}
	exerciseDist(t, db, database.DialectSQLite)
}
func TestMySQLChannelDistribution(t *testing.T) { withMySQLIngress(t, exerciseDist) }

func exerciseDist(t *testing.T, db *sql.DB, dialect database.Dialect) {
	const src int64 = -1001234567890
	const dst int64 = -1001234567891
	var sends, edits, deletes, albums atomic.Int32
	var preparedTexts, preparedAlbums, preparedEdits, clearedCaptions, reviewedSends atomic.Int32
	var protected, noRights atomic.Bool
	mutationRequests := make(chan int64, 3)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Chat    int64   `json:"chat_id"`
			From    int64   `json:"from_chat_id"`
			ID      int64   `json:"message_id"`
			IDs     []int64 `json:"message_ids"`
			Text    string  `json:"text"`
			Caption *string `json:"caption"`
			Media   []struct {
				Kind    string `json:"type"`
				File    string `json:"media"`
				Caption string `json:"caption"`
			} `json:"media"`
			Entities []struct {
				Offset, Length int
				Kind           string `json:"type"`
				URL            string `json:"url"`
			} `json:"entities"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		switch req.URL.Path {
		case "/bot81:test/getChat":
			fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"type":"channel","has_protected_content":%t}}`, body.Chat, protected.Load())
		case "/bot81:test/getChatMember":
			fmt.Fprintf(w, `{"ok":true,"result":{"status":"administrator","user":{"id":81,"is_bot":true},"can_post_messages":%t}}`, !noRights.Load())
		case "/bot81:test/forwardMessage", "/bot81:test/copyMessage":
			if body.Chat != dst || body.From != src {
				t.Error("wrong tenant destination")
			}
			sends.Add(1)
			if body.ID == 57 {
				if body.Caption == nil || *body.Caption != "" {
					t.Error("copy did not explicitly clear the caption")
				}
				clearedCaptions.Add(1)
			}
			if body.ID == 13 {
				fmt.Fprint(w, "lost receipt")
				return
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, 1000+body.ID)
		case "/bot81:test/sendMessage":
			if body.Text == "Review v2 ready" && body.Chat == dst {
				reviewedSends.Add(1)
				fmt.Fprint(w, `{"ok":true,"result":{"message_id":1170}}`)
				return
			}
			if body.Chat != dst || body.Text != "😀 Release ready\n\nFooter\nhttps://t.me/c/1234567890/54" ||
				len(body.Entities) != 2 || body.Entities[0].Kind != "bold" || body.Entities[0].Offset != 11 ||
				body.Entities[0].Length != 5 || body.Entities[1].Kind != "url" {
				t.Error("wrong prepared text or entities", body.Text, body.Entities)
			}
			preparedTexts.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":1054}}`)
		case "/bot81:test/sendMediaGroup":
			if body.Chat != dst || len(body.Media) != 2 || body.Media[0].Kind != "photo" || body.Media[0].File != "prepared-1" ||
				body.Media[0].Caption != "" || body.Media[1].Kind != "photo" || body.Media[1].File != "prepared-2" ||
				body.Media[1].Caption != "release ready\n\nFooter\nhttps://t.me/c/1234567890/56" {
				t.Error("wrong prepared album", body.Media)
			}
			preparedAlbums.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":[{"message_id":1055},{"message_id":1056}]}`)
		case "/bot81:test/editMessageCaption":
			if body.Chat != dst || body.ID != 1056 || body.Caption == nil ||
				*body.Caption != "Edited ready\n\nFooter\nhttps://t.me/c/1234567890/56" {
				t.Error("wrong edited album footer", body)
			}
			preparedEdits.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":1056}}`)
		case "/bot81:test/editMessageText":
			if body.ID == 1031 || body.ID == 1032 || body.ID == 1034 {
				if body.Chat != dst {
					t.Error("source mutation reached the wrong destination")
				}
				select {
				case mutationRequests <- body.ID:
				default:
					t.Error("unexpected additional source mutation")
				}
				fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, body.ID)
				return
			}
			if body.Chat != dst || body.ID != 1005 {
				t.Error("wrong edit target")
			}
			if len(body.Entities) != 1 || body.Entities[0].Offset != 2 || body.Entities[0].Length != 3 || body.Entities[0].URL != "https://example.org" {
				t.Error("lost UTF-16 text_link")
			}
			edits.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":1005}}`)
		case "/bot81:test/deleteMessage":
			if body.Chat != dst || body.ID != 1008 {
				t.Error("wrong delete target")
			}
			deletes.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/bot81:test/copyMessages":
			if body.Chat != dst || len(body.IDs) != 2 || body.IDs[0] != 20 || body.IDs[1] != 21 {
				t.Error("invalid album")
			}
			albums.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":[{"message_id":1020},{"message_id":1021}]}`)
		default:
			t.Errorf("unexpected Telegram method %s", req.URL.Path)
		}
	}))
	defer fixture.Close()
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if err := os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=81:test\nTELEGRAM_WEBHOOK_SECRET=test-secret\nTELEGRAM_WEBHOOK_PUBLIC_URL=\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(env, filepath.Join(dir, "config.json"))
	platform := database.NewPlatformDB(db)
	mk := func() *Runtime {
		r, err := NewMain(cfg, platform, dialect, tg.NewDirectBotAPI(tg.WithDirectBaseURL(fixture.URL)), nil)
		if err != nil {
			t.Fatal(err)
		}
		// SQLite uses a reduced fixture. The real MySQL path enforces the free-plan limit.
		if dialect == database.DialectSQLite {
			r.distribution = distribution.New(platform, dialect, func(context.Context, *database.TenantTx) error { return nil })
		}
		return r
	}
	r, wk := mk(), mk()
	clock := time.Now()
	r.now = func() time.Time { return clock }
	wk.now = r.now
	ctx := t.Context()
	ten, c, err := r.repo.CreateTenant(ctx, "dist-owner", "Dist", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	a := tenant.WithContext(ctx, tenant.Context{TenantID: ten.ID, ActorID: "admin", CommunityID: c.ID})
	bind := func(id int64) *tenant.ManagedChat {
		chat, err := r.repo.BindManagedChat(a, c.ID, id, tenant.ChatTypeChannel, "ch", "")
		if err != nil {
			t.Fatal(err)
		}
		return chat
	}
	source, target := bind(src), bind(dst)
	create := func(from, to, mode string) (distribution.Rule, error) {
		return r.distribution.Save(a, c.ID, distribution.Rule{Source: from, Target: to, Mode: mode, Edits: true, Delete: "mark", Enabled: true})
	}
	rule, err := create(source.ID, target.ID, "copy")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = create(target.ID, source.ID, "native"); !errors.Is(err, distribution.ErrCycle) {
		t.Fatalf("cycle: %v", err)
	}
	other := tenant.WithContext(ctx, tenant.Context{TenantID: "other", ActorID: "other"})
	if list, err := r.distribution.List(other, c.ID); err != nil || len(list) != 0 {
		t.Fatal("cross tenant list")
	}
	date := time.Now().Unix() + 1
	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/telegram/bot/{account_id}", r.Handler)
	send := func(up, id int64, changed int64, extra string) {
		t.Helper()
		kind := "channel_post"
		if changed != 0 {
			kind = "edited_channel_post"
		}
		raw := fmt.Sprintf(`{"update_id":%d,"%s":{"chat":{"id":%d,"type":"channel"},"message_id":%d,"date":%d,"edit_date":%d,%s}}`, up, kind, src, id, date, changed, extra)
		req := httptest.NewRequest("POST", "/webhooks/telegram/bot/main", strings.NewReader(raw))
		req.Header.Set(botapi.HeaderSecretToken, "test-secret")
		resp := httptest.NewRecorder()
		mux.ServeHTTP(resp, req)
		if resp.Code != 200 {
			t.Fatalf("input failed %d", resp.Code)
		}
	}
	proc := func() {
		t.Helper()
		ok, err := wk.ProcessDistribution(ctx)
		if !ok || err != nil {
			t.Fatalf("process: %v %v", ok, err)
		}
		clock = clock.Add(4 * time.Second)
	}
	mapping := func(id int64) distribution.Mapping {
		list, err := r.distribution.Mappings(a, c.ID, rule.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range list {
			if m.SourceID == id {
				return m
			}
		}
		t.Fatalf("no mapping %d", id)
		return distribution.Mapping{}
	}
	send(1, 5, 0, `"text":"first"`)
	send(1, 5, 0, `"text":"first"`)
	proc()
	if m := mapping(5); m.TargetID != 1005 || m.Status != "sent" || sends.Load() != 1 {
		t.Fatalf("publish: %+v", m)
	}
	edit := `"text":"😀new","entities":[{"type":"text_link","offset":2,"length":3,"url":"https://example.org"}]`
	send(4, 5, date+3, edit)
	send(3, 5, date+2, `"text":"old edit"`)
	proc()
	if edits.Load() != 1 || mapping(5).Update != 4 {
		t.Fatal("stale edit won")
	}
	if err = r.distribution.EnqueueDeleted(a, *source, 81, []int64{5}); err != nil {
		t.Fatal(err)
	}
	proc()
	if edits.Load() != 2 || mapping(5).Status != "marked" {
		t.Fatal("missing deletion notice")
	}
	send(5, 5, date+4, `"text":"late"`)
	if mapping(5).Status != "marked" {
		t.Fatal("tombstone revived")
	}
	send(6, 6, 0, `"text":"secret","has_protected_content":true`)
	if m := mapping(6); m.Status != "blocked" || m.Desired.Text != "" {
		t.Fatal("protected text retained")
	}
	send(7, 7, 0, `"text":"access changed"`)
	protected.Store(true)
	proc()
	protected.Store(false)
	if flagged := mapping(7); flagged.Reason != "protected_content" || flagged.Desired.Text != "" || sends.Load() != 1 {
		t.Fatal("live protection ignored")
	}
	noRights.Store(true)
	send(11, 9, 0, `"text":"no rights"`)
	proc()
	noRights.Store(false)
	if mapping(9).Reason != "bot_rights" {
		t.Fatal("target rights ignored")
	}
	send(13, 13, 0, `"text":"ambiguous"`)
	proc()
	if m := mapping(13); m.Status != "unknown" || r.distribution.Retry(a, c.ID, rule.ID, m.ID) == nil {
		t.Fatal("unsafe retry")
	}
	send(20, 20, 0, `"media_group_id":"album","photo":[{"file_id":"a","file_unique_id":"a1"}]`)
	send(21, 21, 0, `"media_group_id":"album","photo":[{"file_id":"b","file_unique_id":"b1"}]`)
	if _, err := db.Exec("UPDATE forward_message_mappings SET due_at=0 WHERE tenant_id=? AND rule_id=? AND source_grouped_id='album'", ten.ID, rule.ID); err != nil {
		t.Fatal(err)
	}
	proc()
	if albums.Load() != 1 || mapping(20).TargetID != 1020 || mapping(21).TargetID != 1021 {
		t.Fatal("album mapping")
	}
	send(23, 23, 0, `"text":"queued"`)
	b1, err := r.distribution.Claim(ctx, 81)
	if err != nil || b1 == nil {
		t.Fatal("cannot claim", err)
	}
	if b2, err := wk.distribution.Claim(ctx, 81); err != nil || b2 != nil {
		t.Fatal("both replicas claimed the same source", err)
	}
	send(24, 23, date+1, `"text":"newest"`)
	if err = r.distribution.Dispatch(ctx, *b1, distribution.Outcome{}, func(context.Context, distribution.Batch) distribution.Outcome {
		t.Fatal("published stale content")
		return distribution.Outcome{}
	}); err != nil {
		t.Fatal(err)
	}
	proc()
	if err = r.distribution.Observe(a, *target, 81, 25, distribution.Content{ID: 1023, Kind: "text", Text: "manual intervention", Changed: date + 2, Edited: true}, false); err != nil {
		t.Fatal(err)
	}
	send(26, 23, date+3, `"text":"source changed again"`)
	if mapping(23).Status != "conflict" {
		t.Fatal("manual target edit overwritten")
	}

	// A third item can be observed after an ordinary album is claimed but
	// before dispatch acquires its send fence.
	const lateAlbum = "late-member"
	readyLateAlbum := func() {
		t.Helper()
		if _, err := db.Exec("UPDATE forward_message_mappings SET due_at=0 WHERE tenant_id=? AND rule_id=? AND source_grouped_id=?", ten.ID, rule.ID, lateAlbum); err != nil {
			t.Fatal(err)
		}
	}
	send(30, 24, 0, `"media_group_id":"late-member","photo":[{"file_id":"late-a","file_unique_id":"la"}]`)
	send(31, 25, 0, `"media_group_id":"late-member","photo":[{"file_id":"late-b","file_unique_id":"lb"}]`)
	readyLateAlbum()
	initial, err := r.distribution.Claim(ctx, 81)
	if err != nil || initial == nil || !initial.Publish || len(initial.Items) != 2 ||
		initial.Items[0].SourceID != 24 || initial.Items[1].SourceID != 25 {
		t.Fatalf("expected the first two album items in the claim: %+v %v", initial, err)
	}
	send(40, 26, 0, `"media_group_id":"late-member","photo":[{"file_id":"late-c","file_unique_id":"lc"}]`)
	if err = r.distribution.Dispatch(ctx, *initial, distribution.Outcome{}, func(context.Context, distribution.Batch) distribution.Outcome {
		t.Fatal("dispatched an album after its membership changed")
		return distribution.Outcome{}
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{24, 25, 26} {
		if m := mapping(id); m.Status != "pending" || m.Lease != "" || m.TargetID != 0 {
			t.Fatalf("album item unavailable for a fresh claim: %+v", m)
		}
	}
	readyLateAlbum()
	current, err := wk.distribution.Claim(ctx, 81)
	if err != nil || current == nil || !current.Publish || len(current.Items) != 3 ||
		current.Items[0].SourceID != 24 || current.Items[1].SourceID != 25 || current.Items[2].SourceID != 26 {
		t.Fatalf("expected all three items in the next claim: %+v %v", current, err)
	}
	if err = wk.distribution.Dispatch(ctx, *current, distribution.Outcome{}, func(context.Context, distribution.Batch) distribution.Outcome {
		return distribution.Outcome{Status: "sent", IDs: []int64{1024, 1025, 1026}}
	}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{24, 25, 26} {
		if m := mapping(id); m.Status != "sent" || m.TargetID != 1000+id {
			t.Fatalf("album receipt did not match its source item: %+v", m)
		}
	}

	// A higher source ID is edited first. A lower-ID edit and a tombstone
	// accepted afterward must wait for it, even when both workers are ready.
	for _, id := range []int64{31, 32, 34} {
		send(100+id, id, 0, `"text":"previously delivered"`)
		proc()
		if m := mapping(id); m.TargetID != 1000+id || m.Status != "sent" {
			t.Fatalf("missing original publication for mutation fixture: %+v", m)
		}
	}
	send(135, 34, date+7, `"text":"first accepted edit"`)
	send(136, 31, date+8, `"text":"second accepted edit"`)
	if err := r.distribution.EnqueueDeleted(a, *source, 81, []int64{32}); err != nil {
		t.Fatal(err)
	}
	highEdit, lowEdit, removal := mapping(34), mapping(31), mapping(32)
	if highEdit.MutationSeq <= 0 || lowEdit.MutationSeq <= highEdit.MutationSeq || removal.MutationSeq <= lowEdit.MutationSeq || !removal.Deleted {
		t.Fatalf("unexpected accepted mutation sequences: first=%d second=%d deleted=%d", highEdit.MutationSeq, lowEdit.MutationSeq, removal.MutationSeq)
	}
	if _, err := db.Exec("UPDATE forward_message_mappings SET due_at=0 WHERE tenant_id=? AND rule_id=? AND source_message_id IN (31,32,34)", ten.ID, rule.ID); err != nil {
		t.Fatal(err)
	}

	type mutationClaim struct {
		worker *Runtime
		batch  *distribution.Batch
		err    error
	}
	mutationCtx, stopMutations := context.WithTimeout(ctx, 10*time.Second)
	defer stopMutations()
	for _, want := range []struct {
		id             int64
		status, edited string
	}{
		{34, "sent", "first accepted edit"},
		{31, "sent", "second accepted edit"},
		{32, "marked", ""},
	} {
		start := make(chan struct{})
		claims := make(chan mutationClaim, 2)
		for _, worker := range []*Runtime{r, wk} {
			go func(worker *Runtime) {
				<-start
				batch, err := worker.distribution.Claim(mutationCtx, 81)
				claims <- mutationClaim{worker: worker, batch: batch, err: err}
			}(worker)
		}
		close(start)
		var chosen mutationClaim
		for range 2 {
			result := <-claims
			if result.err != nil {
				t.Fatal(result.err)
			}
			if result.batch == nil {
				continue
			}
			if chosen.batch != nil {
				t.Fatal("two mutations were claimed simultaneously for one rule")
			}
			chosen = result
		}
		if batch := chosen.batch; batch == nil || batch.Publish || len(batch.Items) != 1 || batch.Items[0].SourceID != want.id {
			t.Fatalf("next mutation should be source %d, got %+v", want.id, batch)
		}
		if worked, err := chosen.worker.processDistribution(mutationCtx, func(context.Context, int64) (*distribution.Batch, error) {
			return chosen.batch, nil
		}); err != nil || !worked {
			t.Fatalf("cannot dispatch mutation for source %d: %v %v", want.id, worked, err)
		}
		select {
		case targetID := <-mutationRequests:
			if targetID != 1000+want.id {
				t.Fatalf("mutation for source %d reached target message %d", want.id, targetID)
			}
		default:
			t.Fatalf("mutation for source %d never reached Telegram", want.id)
		}
		if m := mapping(want.id); m.Status != want.status || (want.edited != "" && m.Applied.Text != want.edited) {
			t.Fatalf("mutation for source %d was not persisted: %+v", want.id, m)
		}
		clock = clock.Add(4 * time.Second)
	}

	rule.Filters = &distribution.RuleFilters{OriginalOnly: true, Keywords: []string{"release"},
		Blacklist: []string{"ads"}, OutputBlacklist: []string{"block-output"},
		MediaKinds: []string{"photo"}, MaxMediaBytes: 100}
	rule, err = r.distribution.Save(a, c.ID, rule)
	if err != nil {
		t.Fatal(err)
	}
	priorSends := sends.Load()
	send(27, 40, 0, `"text":"release","forward_origin":{"type":"hidden_user","date":1,"sender_user_name":"Fixture"}`)
	proc()
	send(28, 41, 0, `"text":"Release ADS"`)
	proc()
	send(29, 42, 0, `"text":"release block-output"`)
	proc()
	if mapping(40).Reason != "filter_forwarded" || mapping(41).Reason != "filter_keywords" ||
		mapping(42).Reason != "filter_output" || sends.Load() != priorSends {
		t.Fatal("a blocked message reached Telegram")
	}
	send(32, 43, 0, `"text":"Release notes"`)
	proc()
	if m := mapping(43); m.Status != "sent" || m.TargetID != 1043 || sends.Load() != priorSends+1 {
		t.Fatal("an allowed message was not delivered")
	}
	send(33, 50, 0, `"media_group_id":"filter-album","caption":"Release album","photo":[{"file_id":"c","file_unique_id":"c1","file_size":43}]`)
	send(34, 51, 0, `"media_group_id":"filter-album","photo":[{"file_id":"d","file_unique_id":"d1","file_size":101}]`)
	if _, err := db.Exec("UPDATE forward_message_mappings SET due_at=0 WHERE tenant_id=? AND rule_id=? AND source_grouped_id='filter-album'", ten.ID, rule.ID); err != nil {
		t.Fatal(err)
	}
	proc()
	if mapping(50).Reason != "filter_media_size" || mapping(51).Reason != "filter_media_size" || albums.Load() != 1 {
		t.Fatal("the album attachment limit did not block the complete album")
	}
	rule.Filters = &distribution.RuleFilters{
		Replacements: []distribution.TextReplacement{{Pattern: "draft", Replacement: "ready"}},
		Footer:       "Footer", SourceLink: true,
	}
	rule, err = r.distribution.Save(a, c.ID, rule)
	if err != nil {
		t.Fatal(err)
	}
	const sourcePayload = `"text":"😀 Release draft","entities":[{"type":"bold","offset":11,"length":5}]`
	send(35, 54, 0, sourcePayload)
	proc()
	if m := mapping(54); m.Status != "sent" || m.TargetID != 1054 || m.Applied.Text == "😀 Release draft" || preparedTexts.Load() != 1 {
		t.Fatalf("prepared text was not committed: %+v", m)
	}
	snapshot, ok := distribution.DecodeUpdate([]byte(fmt.Sprintf(`{"channel_post":{"message_id":54,"date":%d,%s}}`, date, sourcePayload)))
	if !ok {
		t.Fatal("source snapshot could not be decoded")
	}
	snapshot.SourcePTS = 100
	if err := r.distribution.Observe(a, *source, 81, 0, snapshot, false); err != nil {
		t.Fatal(err)
	}
	if m := mapping(54); m.Status != "sent" || m.SourcePTS != snapshot.SourcePTS || m.Desired.Text != "" {
		t.Fatalf("catch-up queued the unchanged original again: %+v", m)
	}
	send(36, 55, 0, `"media_group_id":"prepared-album","photo":[{"file_id":"prepared-1","file_unique_id":"p1"}]`)
	send(37, 56, 0, `"media_group_id":"prepared-album","caption":"release draft","photo":[{"file_id":"prepared-2","file_unique_id":"p2"}]`)
	if _, err := db.Exec("UPDATE forward_message_mappings SET due_at=0 WHERE tenant_id=? AND rule_id=? AND source_grouped_id='prepared-album'", ten.ID, rule.ID); err != nil {
		t.Fatal(err)
	}
	proc()
	if preparedAlbums.Load() != 1 || mapping(55).Applied.FooterAnchor || !mapping(56).Applied.FooterAnchor {
		t.Fatal("the album has an incorrect footer anchor")
	}
	send(38, 56, date+3, `"media_group_id":"prepared-album","caption":"Edited draft","photo":[{"file_id":"prepared-2","file_unique_id":"p2"}]`)
	proc()
	if preparedEdits.Load() != 1 || !mapping(56).Applied.FooterAnchor {
		t.Fatal("caption edit lost the persisted footer anchor")
	}
	rule.Filters = &distribution.RuleFilters{Replacements: []distribution.TextReplacement{{Pattern: "draft", Replacement: ""}}}
	rule, err = r.distribution.Save(a, c.ID, rule)
	if err != nil {
		t.Fatal(err)
	}
	send(39, 57, 0, `"caption":"draft","photo":[{"file_id":"empty-caption","file_unique_id":"empty"}]`)
	proc()
	if m := mapping(57); m.Status != "sent" || m.Applied.Text != "" || clearedCaptions.Load() != 1 {
		t.Fatalf("an empty prepared caption reverted to the original: %+v", m)
	}
	changedSource := mapping(54).Applied
	changedSource.SourcePTS = snapshot.SourcePTS + 1
	if err := r.distribution.Observe(a, *source, 81, 0, changedSource, false); err != nil {
		t.Fatal(err)
	}
	if m := mapping(54); m.Status != "pending" || m.Desired.Text != changedSource.Text {
		t.Fatalf("new source content was mistaken for its previous publication: %+v", m)
	}
	if err = r.distribution.Remove(a, c.ID, rule.ID, rule.Revision); err != nil {
		t.Fatal(err)
	}
	rule, err = create(source.ID, target.ID, "native")
	if err != nil {
		t.Fatal(err)
	}
	rule.Delete = "delete"
	rule, err = r.distribution.Save(a, c.ID, rule)
	if err != nil {
		t.Fatal(err)
	}
	send(60, 8, 0, `"text":"native"`)
	proc()
	if err = r.distribution.EnqueueDeleted(a, *source, 81, []int64{8}); err != nil {
		t.Fatal(err)
	}
	proc()
	if deletes.Load() != 1 || mapping(8).Status != "removed" {
		t.Fatal("explicit target deletion")
	}
	if err := r.distribution.Remove(a, c.ID, rule.ID, rule.Revision); err != nil {
		t.Fatal(err)
	}
	rule, err = create(source.ID, target.ID, "copy")
	if err != nil {
		t.Fatal(err)
	}
	rule.Filters = &distribution.RuleFilters{RequireReview: true, Replacements: []distribution.TextReplacement{{Pattern: "draft", Replacement: "ready"}}}
	rule, err = r.distribution.Save(a, c.ID, rule)
	if err != nil {
		t.Fatal(err)
	}
	queued := func() distribution.DeliveryReview {
		t.Helper()
		page, err := r.distribution.ReviewQueue(a, c.ID, "")
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("expected one review: %+v %v", page, err)
		}
		return page.Items[0]
	}
	decide := func(item distribution.DeliveryReview, decision string, want error) {
		t.Helper()
		if err := r.distribution.DecideReview(a, c.ID, item.ID, decision); !errors.Is(err, want) {
			t.Fatalf("%s review %s: %v, want %v", decision, item.ID, err, want)
		}
	}
	send(62, 70, 0, `"text":"Review v1 draft"`)
	proc()
	first := queued()
	if m := mapping(70); m.Status != "awaiting_review" || m.TargetID != 0 || reviewedSends.Load() != 0 ||
		len(first.Items) != 1 || first.Items[0].Text != "Review v1 ready" || first.Items[0].Link != "https://t.me/c/1234567890/70" {
		t.Fatalf("unapproved delivery or wrong review: %+v %+v", m, first)
	}
	if page, err := r.distribution.ReviewQueue(other, c.ID, ""); err != nil || len(page.Items) != 0 {
		t.Fatalf("foreign review queue: %+v %v", page, err)
	}
	if err := r.distribution.DecideReview(other, c.ID, first.ID, "approve"); !errors.Is(err, distribution.ErrMissing) {
		t.Fatalf("foreign decision: %v", err)
	}
	send(63, 70, date+8, `"text":"Review v2 draft"`)
	proc()
	second := queued()
	if second.ID == first.ID || second.Items[0].Text != "Review v2 ready" {
		t.Fatalf("source edit kept a stale preview: %+v", second)
	}
	decide(first, "approve", distribution.ErrConflict)
	decide(second, "approve", nil)
	decide(second, "approve", distribution.ErrConflict)
	var state, reviewer, preview string
	if err := db.QueryRow("SELECT state,reviewer_id,preview_json FROM forward_delivery_reviews WHERE id=?", second.ID).Scan(&state, &reviewer, &preview); err != nil ||
		state != "approved" || reviewer != "admin" || preview != "" {
		t.Fatalf("decision audit: %q %q %q %v", state, reviewer, preview, err)
	}
	noRights.Store(true)
	proc()
	if m := mapping(70); m.Status != "blocked" || m.Reason != "bot_rights" || reviewedSends.Load() != 0 {
		t.Fatalf("an approval bypassed current Telegram permissions: %+v", m)
	}
	noRights.Store(false)
	if err := r.distribution.Retry(a, c.ID, rule.ID, mapping(70).ID); err != nil {
		t.Fatal(err)
	}
	proc()
	if m := mapping(70); m.Status != "sent" || m.TargetID != 1170 || reviewedSends.Load() != 1 {
		t.Fatalf("approved snapshot was not delivered exactly once: %+v", m)
	}
	send(64, 70, date+9, `"text":"Review v3 draft"`)
	proc()
	editReview := queued()
	if err := r.distribution.Observe(a, *target, 81, 500, distribution.Content{ID: 1170, Kind: "text", Text: "manual target edit", Changed: date + 120, Edited: true}, false); err != nil {
		t.Fatal(err)
	}
	if m := mapping(70); m.Status != "conflict" || m.Reason != distribution.TargetChanged {
		t.Fatalf("target edit did not invalidate the review: %+v", m)
	}
	decide(editReview, "approve", distribution.ErrConflict)
	readyAlbum := func() {
		t.Helper()
		if _, err := db.Exec("UPDATE forward_message_mappings SET due_at=0 WHERE tenant_id=? AND rule_id=? AND source_grouped_id='review-album'", ten.ID, rule.ID); err != nil {
			t.Fatal(err)
		}
	}
	send(65, 71, 0, `"media_group_id":"review-album","photo":[{"file_id":"review-1","file_unique_id":"r1"}]`)
	send(66, 72, 0, `"media_group_id":"review-album","photo":[{"file_id":"review-2","file_unique_id":"r2"}]`)
	readyAlbum()
	proc()
	album := queued()
	send(67, 73, 0, `"media_group_id":"review-album","photo":[{"file_id":"review-3","file_unique_id":"r3"}]`)
	readyAlbum()
	proc()
	expanded := queued()
	if len(album.Items) != 2 || expanded.ID == album.ID || len(expanded.Items) != 3 || expanded.Items[2].SourceID != 73 {
		t.Fatalf("album expansion kept the old approval: %+v %+v", album, expanded)
	}
	decide(album, "approve", distribution.ErrConflict)
	decide(expanded, "reject", nil)
	for _, id := range []int64{71, 72, 73} {
		if m := mapping(id); m.Status != "rejected" || m.Reason != "review_rejected" || m.TargetID != 0 {
			t.Fatalf("album rejection: %+v", m)
		}
	}
	send(68, 73, date+10, `"media_group_id":"review-album","caption":"Updated draft","photo":[{"file_id":"review-3","file_unique_id":"r3"}]`)
	readyAlbum()
	proc()
	changedAlbum := queued()
	if changedAlbum.ID == expanded.ID || len(changedAlbum.Items) != 3 || changedAlbum.Items[2].Text != "Updated ready" {
		t.Fatalf("rejected album did not return to review after changing: %+v", changedAlbum)
	}
	if err := r.distribution.EnqueueDeleted(a, *source, 81, []int64{73}); err != nil {
		t.Fatal(err)
	}
	readyAlbum()
	proc()
	decide(changedAlbum, "approve", distribution.ErrConflict)
	remaining := queued()
	if len(remaining.Items) != 2 || mapping(73).Status != "removed" {
		t.Fatalf("withdrawn source is still eligible for approval: %+v", remaining)
	}
	decisions := make(chan error, 2)
	for range 2 {
		go func() { decisions <- r.distribution.DecideReview(a, c.ID, remaining.ID, "reject") }()
	}
	firstDecision, secondDecision := <-decisions, <-decisions
	if !(firstDecision == nil && errors.Is(secondDecision, distribution.ErrConflict) ||
		secondDecision == nil && errors.Is(firstDecision, distribution.ErrConflict)) {
		t.Fatalf("concurrent decisions did not serialize: %v %v", firstDecision, secondDecision)
	}
	send(69, 31, 0, `"text":"pending private"`)
	if err = r.repo.RemoveManagedChat(a, c.ID, target.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := wk.ProcessDistribution(ctx); ok || err != nil {
		t.Fatal("dispatch after unbind")
	}
	var reviews int
	if err := db.QueryRow("SELECT COUNT(*) FROM forward_delivery_reviews WHERE tenant_id=? AND rule_id=?", ten.ID, rule.ID).Scan(&reviews); err != nil || reviews != 0 {
		t.Fatalf("detached forwarding rule retained review data: %d %v", reviews, err)
	}
}
