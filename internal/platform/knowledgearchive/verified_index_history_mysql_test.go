// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package knowledgearchive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/channelsearch"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLVerifiedChannelIndexHistory(t *testing.T) {
	raw, cfg := newArchiveMySQLFixture(t)
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = cfg.DBName
	if _, err = runner.Apply(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	db := database.NewPlatformDB(raw)
	repo := tenantstore.NewRepository(db)
	ten, community, err := repo.CreateTenant(t.Context(), "history", "History fixture", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	actor := tenant.Context{TenantID: ten.ID, CommunityID: community.ID, ActorID: database.NewUUIDv7Hex()}
	ctx := tenant.WithContext(t.Context(), actor)
	bound, err := repo.BindManagedChat(ctx, community.ID, -1002345678910, tenant.ChatTypeChannel, "fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	chat := *bound
	now := time.Now()
	input := VerifiedIndexHistory{MainBotID: 78451, EnrollmentRevision: 1, Generation: now.UnixMilli(), Since: now.Add(-48 * time.Hour).Unix(), DeviceID: database.NewUUIDv7Hex()}
	_, err = raw.ExecContext(ctx, `INSERT INTO channel_index_enrollments
 (tenant_id,community_id,managed_chat_id,telegram_chat_id,main_bot_id,creator_user_id,creator_telegram_id,enabled,revision,started_at,verified_at,updated_by,updated_at)
 VALUES (?,?,?,?,?,?,9201,TRUE,1,?,?,?,?)`, chat.TenantID, chat.CommunityID, chat.ID, chat.TelegramChatID, input.MainBotID, actor.ActorID, input.Generation, input.Generation, actor.ActorID, input.Generation)
	if err != nil {
		t.Fatal(err)
	}

	received := make(chan channelsearch.Document, 64)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			_ = json.NewEncoder(w).Encode(map[string]bool{"acknowledged": true})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/_bulk" {
			http.NotFound(w, r)
			return
		}
		dec := json.NewDecoder(r.Body)
		var items []map[string]map[string]int
		for {
			var action json.RawMessage
			if err := dec.Decode(&action); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Error(err)
				return
			}
			var doc channelsearch.Document
			if err := dec.Decode(&doc); err != nil {
				t.Error(err)
				return
			}
			received <- doc
			items = append(items, map[string]map[string]int{"index": {"status": 201}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	}))
	defer api.Close()
	index, err := channelsearch.NewOpenSearch(api.URL, "history-fixture", "", "")
	if err != nil {
		t.Fatal(err)
	}
	projector := channelindex.NewProjector(db, index, input.MainBotID)
	archive := NewStore(db.Scoped(), database.DialectMySQL).WithSourceCapture(projector.CaptureSince, projector.Observe)
	commit := func(c context.Context, page VerifiedIndexHistory, rollback bool) (int, error) {
		var n int
		e := db.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error {
			var e error
			n, e = archive.ImportVerifiedIndexHistory(c, tx, chat, page)
			if e == nil && rollback {
				return context.Canceled
			}
			return e
		})
		return n, e
	}
	published := now.Add(-24 * time.Hour).Unix()
	post := Mutation{MessageID: 51, PublishedAt: published, ChangedAt: published, Text: "synthetic original", ProtectionKnown: true}
	// A genuine empty final page is valid under a current grant.
	if n, e := commit(ctx, input, false); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	input.Items = []Mutation{post}
	if _, e := commit(ctx, input, true); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	if state, e := archive.State(ctx, chat); e != nil || state.Revision != 0 || state.Enabled {
		t.Fatalf("rolled-back import persisted: %+v %v", state, e)
	}
	other := actor
	other.ActorID = database.NewUUIDv7Hex()
	if _, e := commit(tenant.WithContext(t.Context(), other), input, false); !errors.Is(e, channelindex.ErrConflict) {
		t.Fatalf("wrong creator: %v", e)
	}
	stale := input
	stale.EnrollmentRevision++
	if _, e := commit(ctx, stale, false); !errors.Is(e, channelindex.ErrConflict) {
		t.Fatalf("stale enrollment: %v", e)
	}
	if n, e := commit(ctx, input, false); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	if n, e := commit(ctx, input, false); e != nil || n != 0 {
		t.Fatalf("replayed page: %d %v", n, e)
	}
	if state, e := archive.State(ctx, chat); e != nil || state.Enabled || state.Revision != 1 {
		t.Fatalf("private archive or revision changed: %+v %v", state, e)
	}
	worker, stop := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { defer close(stopped); projector.Run(worker, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	defer func() { stop(); <-stopped }()
	waitDoc := func(wantText string, wantDeleted bool, after int64) channelsearch.Document {
		t.Helper()
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		for {
			select {
			case d := <-received:
				if d.MessageID == post.MessageID && d.Revision > after && d.Text == wantText && d.Deleted == wantDeleted {
					if d.TenantID != ten.ID || d.CommunityID != community.ID || d.AssetID != chat.ID || d.Generation != input.Generation || d.PublishedAt != published {
						t.Fatal("wrong projected scope", d.Reference)
					}
					return d
				}
			case <-timer.C:
				t.Fatalf("projection did not deliver expected version after %d", after)
			}
		}
	}
	initial := waitDoc(post.Text, false, 0)
	if ok, e := archive.AcceptWebhookSource(ctx, chat, post); e != nil || !ok {
		t.Fatalf("enrolled history edit denied with private archive off: %v", e)
	}
	unverified := post
	unverified.MessageID++
	if ok, e := archive.AcceptWebhookSource(ctx, chat, unverified); e != nil || ok {
		t.Fatalf("unenrolled old post admitted: %v", e)
	}
	if _, err = archive.SetEnabled(ctx, chat, true); err != nil {
		t.Fatal(err)
	}
	policy, err := archive.SetChannelAI(ctx, chat, ChannelAISettings{Assistant: true, Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	ref := []Source{{MessageID: post.MessageID, Revision: initial.Revision}}
	if _, err = archive.ChannelSources(ForTelegram(ctx), chat, policy.Version, true, 1, ref); !errors.Is(err, ErrNoSources) {
		t.Fatalf("history granted generic group evidence: %v", err)
	}
	if rows, e := archive.ChannelIndexSources(ctx, chat, policy.Version, input.EnrollmentRevision, 1, ref); e != nil || len(rows) != 1 || rows[0].Text != post.Text {
		t.Fatal(rows, e)
	}
	edit := post
	edit.Text = "synthetic live edit"
	edit.ChangedAt++
	edit.ProtectionKnown = false
	if err = archive.ApplyBotPost(ctx, chat, 71, edit); err != nil {
		t.Fatal(err)
	}
	invalid := waitDoc("", true, initial.Revision)
	if n, e := commit(ctx, input, false); e != nil || n != 0 {
		t.Fatalf("old history replaced an edit: %d %v", n, e)
	}
	if _, e := archive.ChannelIndexSources(ctx, chat, policy.Version, input.EnrollmentRevision, 1, ref); !errors.Is(e, ErrNoSources) {
		t.Fatalf("stale reference: %v", e)
	}
	edit.ProtectionKnown = true
	input.Items = []Mutation{edit}
	if n, e := commit(ctx, input, false); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	confirmed := waitDoc(edit.Text, false, invalid.Revision)
	if confirmed.Revision <= invalid.Revision {
		t.Fatal("proof did not advance external revision")
	}
	ref[0].Revision = confirmed.Revision
	if rows, e := archive.ChannelIndexSources(ctx, chat, policy.Version, input.EnrollmentRevision, 1, ref); e != nil || len(rows) != 1 || rows[0].Text != edit.Text {
		t.Fatal(rows, e)
	}
	// Protection can change with identical text and no new canonical revision.
	protected := edit
	protected.Protected = true
	protected.ChangedAt++
	if err = archive.ApplyBotPost(ctx, chat, 72, protected); err != nil {
		t.Fatal(err)
	}
	waitDoc("", true, confirmed.Revision)
	if n, e := commit(ctx, input, false); e != nil || n != 0 {
		t.Fatalf("protected replay: %d %v", n, e)
	}
	if _, e := archive.ChannelIndexSources(ctx, chat, policy.Version, input.EnrollmentRevision, 1, ref); !errors.Is(e, ErrNoSources) {
		t.Fatalf("revoked version hydrated: %v", e)
	}
	unknown := post
	unknown.MessageID++
	if err = archive.Apply(ctx, chat, 90, []Mutation{{MessageID: unknown.MessageID, Deleted: true}}); err != nil {
		t.Fatal(err)
	}
	input.Items = []Mutation{unknown}
	if n, e := commit(ctx, input, false); e != nil || n != 0 {
		t.Fatalf("delayed history revived a deletion: %d %v", n, e)
	}
}
