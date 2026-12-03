// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/gotd/td/tg"
)

func TestMySQLForwardingRuleEditKeepsHistory(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	manager := &db.Manager{DB: raw}
	if err := manager.InitMainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	repo := tenantstore.NewRepository(manager.PlatformDB())
	account, community, err := repo.CreateTenant(ctx, "rule-edit", "Rule editor fixture", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	scope := tenant.WithContext(ctx, tenant.Context{TenantID: account.ID, CommunityID: community.ID, ActorID: "fixture-owner"})
	bind := func(id int64, title string) string {
		t.Helper()
		channel, err := repo.BindManagedChat(scope, community.ID, id, tenant.ChatTypeChannel, title, "")
		if err != nil {
			t.Fatal(err)
		}
		return channel.ID
	}
	source := bind(-1001789045601, "Source")
	target := bind(-1001789045602, "Target")
	nextTarget := bind(-1001789045603, "Next destination")
	// A replacement reuses the quota slot of the active rule.
	admissions := 0
	store := distribution.New(manager.PlatformDB(), database.DialectMySQL, func(context.Context, *database.TenantTx) error {
		admissions++
		if admissions > 1 {
			return errors.New("quota full")
		}
		return nil
	})
	rule, err := store.Save(scope, community.ID, distribution.Rule{
		Source: source, Target: target, Mode: "copy", Delete: "keep", Enabled: true,
		Filters: &distribution.RuleFilters{Keywords: []string{"release"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.ExecContext(ctx, `INSERT INTO forward_message_mappings
		(id,tenant_id,community_id,rule_id,source_chat_id,source_message_id,target_chat_id,target_message_id,
		bot_id,source_time,source_update,desired_json,applied_json,sync_status,updated_at)
		VALUES(?,?,?,?,?,9,?,55,123,1,1,'','','sent',1),
		      (?,?,?,?,?,10,?,0,123,2,2,'','','sending',2)`,
		database.NewUUIDv7Hex(), account.ID, community.ID, rule.ID, rule.SourceChat, rule.TargetChat,
		database.NewUUIDv7Hex(), account.ID, community.ID, rule.ID, rule.SourceChat, rule.TargetChat)
	if err != nil {
		t.Fatal(err)
	}
	changed := rule
	changed.Mode = "native"
	changed.Filters = nil
	next, err := store.Save(scope, community.ID, changed)
	if err != nil || next.ID == rule.ID || next.Mode != "native" || next.Revision <= rule.Revision || next.Filters == nil || len(next.Filters.Keywords) != 1 {
		t.Fatalf("same-pair mode edit failed: %+v %v", next, err)
	}
	if active, err := store.List(scope, community.ID); err != nil || len(active) != 1 || active[0].ID != next.ID {
		t.Fatalf("expected one current rule: %+v %v", active, err)
	}
	history, err := store.Mappings(scope, community.ID, next.ID)
	if err != nil || len(history) != 2 || history[0].Status != "unknown" || history[1].Status != "sent" || history[1].TargetID != 55 {
		t.Fatalf("delivery history lost or requeued: %+v %v", history, err)
	}
	if _, err := store.Save(scope, community.ID, rule); !errors.Is(err, distribution.ErrMissing) {
		t.Fatalf("archived rule was editable: %v", err)
	}
	next.Target = nextTarget
	latest, err := store.Save(scope, community.ID, next)
	if err != nil || latest.Target != nextTarget {
		t.Fatalf("target edit failed: %+v %v", latest, err)
	}
	history, err = store.Mappings(scope, community.ID, latest.ID)
	if err != nil || len(history) != 2 {
		t.Fatalf("older deliveries disappeared after two edits: %+v %v", history, err)
	}
}

func TestMySQLOriginalUserBotDeliveryClaims(t *testing.T) {
	raw := isolatedMySQLWikiStore(t).DB
	ctx := tenant.WithContext(t.Context(), tenant.DefaultSelfHostedContext("operator", "en-US"))
	manager := &db.Manager{DB: raw}
	if err := manager.InitMainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	repo := tenantstore.NewRepository(manager.PlatformDB())
	store := distribution.New(manager.PlatformDB(), database.DialectMySQL, func(context.Context, *database.TenantTx) error { return nil })
	online := true
	store.UseOriginalUserBot(func() bool { return online })
	const botID int64 = 81
	add := func(targetID int64, mode string) distribution.Rule {
		t.Helper()
		dst, err := repo.BindManagedChat(ctx, tenant.DefaultCommunityID, targetID, tenant.ChatTypeChannel, "Target", "")
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.Save(ctx, tenant.DefaultCommunityID, distribution.Rule{
			Target: dst.ID, Mode: mode, Delete: "keep", Enabled: true,
			External: &distribution.ExternalSource{
				ChatID: -1001789045600, Username: "originalfixture", Title: "Fixture source", UserBot: distribution.OriginalUserBotID,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = raw.ExecContext(ctx, `INSERT INTO forward_message_mappings
      (id,tenant_id,community_id,rule_id,source_chat_id,source_message_id,target_chat_id,
      bot_id,source_time,source_update,desired_json,applied_json,sync_status,updated_at)
      VALUES(?,?,?,?,?,19,?,81,1,1,'{"id":19,"kind":"text","text":"fixture"}','','pending',1)`,
			database.NewUUIDv7Hex(), rule.Tenant, rule.Community, rule.ID, rule.SourceChat, rule.TargetChat)
		if err != nil {
			t.Fatal(err)
		}
		return rule
	}
	copyRule := add(-1001789045601, "copy")
	checked := time.Now()
	fallback := checked.Add(5 * time.Minute).UnixMilli()
	if _, err := raw.ExecContext(ctx, `INSERT INTO forward_reconciliation
		(rule_id,tenant_id,community_id,bot_id,side,pts,status,checked_at,due_at,earliest_at)
		VALUES(?,?,?,?,'source',19,'current',?,?,?)`,
		copyRule.ID, copyRule.Tenant, copyRule.Community, botID, checked.UnixMilli(), fallback, fallback); err != nil {
		t.Fatal(err)
	}
	guard := func(context.Context, *database.TenantTx) error { return nil }
	hints := map[int64]int64{copyRule.SourceChat: 20}
	if err := store.WakeUserBotSources(ctx, distribution.OriginalUserBotID, botID, hints, guard); err != nil {
		t.Fatal(err)
	}
	work, err := store.ClaimUserBotReconciliation(ctx, botID, distribution.OriginalUserBotID)
	if err != nil || work == nil || work.Rule.ID != copyRule.ID || work.PTS != 19 {
		t.Fatalf("socket hint should wake the original source without advancing its cursor: %+v, %v", work, err)
	}
	if err := store.FinishCollected(ctx, *work, distribution.ReconciliationResult{
		State: distribution.ReconciliationUnavailable, Delay: time.Minute, Earliest: time.Minute,
	}, guard); err != nil {
		t.Fatal(err)
	}
	if err := store.WakeUserBotSources(ctx, distribution.OriginalUserBotID, botID, hints, guard); err != nil {
		t.Fatal(err)
	}
	if work, err := store.ClaimUserBotReconciliation(ctx, botID, distribution.OriginalUserBotID); err != nil || work != nil {
		t.Fatalf("socket hint bypassed a failed read's retry interval: %+v, %v", work, err)
	}

	nativePost := &tg.Message{}
	nativePost.SetRichMessage(tg.RichMessage{Blocks: []tg.PageBlockClass{
		&tg.PageBlockHeading1{Text: &tg.TextPlain{Text: "Rich-only source"}},
	}})
	rich, ok := distribution.FromMTProto(&mtproto.IncomingMessage{
		ID: 19, Date: time.Now(), IsBroadcast: true, Raw: nativePost,
	}, false)
	if !ok {
		t.Fatal("Rich post was skipped during source normalization")
	}
	richJSON, err := json.Marshal(rich)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, "UPDATE forward_message_mappings SET desired_json=? WHERE tenant_id=? AND rule_id=?",
		string(richJSON), copyRule.Tenant, copyRule.ID); err != nil {
		t.Fatal(err)
	}
	if b, err := store.Claim(ctx, botID); b != nil || err != nil {
		t.Fatalf("a shared worker claimed an original UserBot copy: %v %v", b, err)
	}
	b, err := store.ClaimOriginal(ctx, botID)
	if b == nil || err != nil || b.Rule.ID != copyRule.ID {
		t.Fatalf("the original worker did not claim its copy: %v %v", b, err)
	}
	online = false
	err = store.Dispatch(ctx, *b, distribution.Outcome{}, func(context.Context, distribution.Batch) distribution.Outcome {
		t.Fatal("attempted to send with a disconnected original account")
		return distribution.Outcome{}
	})
	records, readErr := store.Mappings(ctx, copyRule.Community, copyRule.ID)
	if err != nil || readErr != nil || len(records) != 1 || records[0].Status != "pending" || records[0].Reason != "source_account_offline" {
		t.Fatalf("a temporary disconnect permanently blocked a copy: %+v %v %v", records, err, readErr)
	}
	if _, err := raw.ExecContext(ctx, "UPDATE forward_message_mappings SET due_at=0 WHERE tenant_id=? AND rule_id=?", copyRule.Tenant, copyRule.ID); err != nil {
		t.Fatal(err)
	}
	online = true
	b, err = store.ClaimOriginal(ctx, botID)
	if b == nil || err != nil || b.Rule.ID != copyRule.ID {
		t.Fatalf("copy was not reclaimed after reconnect: %v %v", b, err)
	}
	if err := store.Dispatch(ctx, *b, distribution.Outcome{}, func(_ context.Context, b distribution.Batch) distribution.Outcome {
		if !b.Publish || !mtproto.EqualRichDocuments(b.Items[0].Desired.Rich, rich.Rich) {
			t.Fatal("Rich block information was lost while queued for the original worker")
		}
		return distribution.Outcome{Status: "sent", IDs: []int64{72}, Applied: []distribution.Content{b.Items[0].Desired}}
	}); err != nil {
		t.Fatal(err)
	}
	records, readErr = store.Mappings(ctx, copyRule.Community, copyRule.ID)
	if readErr != nil || len(records) != 1 || records[0].TargetID != 72 || !mtproto.EqualRichDocuments(records[0].Applied.Rich, rich.Rich) {
		t.Fatalf("the native Rich receipt or its content was lost: %+v %v", records, readErr)
	}
	native := add(-1001789045602, "native")
	if b, err := store.ClaimOriginal(ctx, botID); b != nil || err != nil {
		t.Fatalf("copy dispatch claimed a native forward: %v %v", b, err)
	}
	b, err = store.ClaimNative(ctx, botID, distribution.OriginalUserBotID)
	if b == nil || err != nil || b.Rule.ID != native.ID {
		t.Fatalf("original native dispatch did not claim its forward: %v %v", b, err)
	}
	if err := store.DispatchNative(ctx, *b, distribution.Outcome{}, func(context.Context, *database.TenantTx) error {
		return nil
	}, func(_ context.Context, b distribution.Batch) distribution.Outcome {
		return distribution.Outcome{Status: "sent", IDs: []int64{73}, Applied: []distribution.Content{b.Items[0].Desired}}
	}); err != nil {
		t.Fatal(err)
	}
	records, err = store.Mappings(ctx, native.Community, native.ID)
	if err != nil || len(records) != 1 || records[0].Status != "sent" || records[0].TargetID != 73 {
		t.Fatalf("original native receipt was not saved: %+v %v", records, err)
	}

	t.Run("parallel targets preserve destination order", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		other := distribution.New(manager.PlatformDB(), database.DialectMySQL, guard)
		other.UseOriginalUserBot(func() bool { return true })
		independentTarget, err := repo.BindManagedChat(ctx, copyRule.Community, -1001789045603, tenant.ChatTypeChannel, "Independent target", "")
		if err != nil {
			t.Fatal(err)
		}
		addCopy := func(target string, source int64, username string) distribution.Rule {
			t.Helper()
			rule, err := store.Save(ctx, copyRule.Community, distribution.Rule{
				Target: target, Mode: "copy", Delete: "keep", Enabled: true,
				External: &distribution.ExternalSource{
					ChatID: source, Username: username, Title: "Fixture source", UserBot: distribution.OriginalUserBotID,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			return rule
		}
		sameTarget := addCopy(copyRule.Target, -1001789045604, "otheroriginalfixture")
		independent := addCopy(independentTarget.ID, copyRule.SourceChat, copyRule.External.Username)
		insert := func(rule distribution.Rule, messageID, due int64, item distribution.Content) {
			t.Helper()
			item.ID = messageID
			content, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			_, err = raw.ExecContext(ctx, `INSERT INTO forward_message_mappings
				(id,tenant_id,community_id,rule_id,source_chat_id,source_message_id,source_grouped_id,target_chat_id,
				 bot_id,source_time,source_update,desired_json,applied_json,sync_status,updated_at,due_at)
				VALUES(?,?,?,?,?,?,?,?,?,1,1,?,'','pending',1,?)`, database.NewUUIDv7Hex(), rule.Tenant, rule.Community,
				rule.ID, rule.SourceChat, messageID, item.Album, rule.TargetChat, botID, string(content), due)
			if err != nil {
				t.Fatal(err)
			}
		}
		text := distribution.Content{Kind: "text", Text: "fixture"}
		insert(copyRule, 20, 1, text)
		insert(sameTarget, 19, 2, text)
		insert(copyRule, 21, 3, text)
		insert(independent, 19, 4, text)

		claim := func(worker *distribution.Store, rule distribution.Rule, messageID int64) *distribution.Batch {
			t.Helper()
			batch, err := worker.ClaimOriginal(ctx, botID)
			if err != nil || batch == nil || batch.Rule.ID != rule.ID || len(batch.Items) != 1 || batch.Items[0].SourceID != messageID {
				t.Fatalf("want rule %s message %d, got %+v (%v)", rule.ID, messageID, batch, err)
			}
			return batch
		}
		assertTargetBlocked := func() {
			t.Helper()
			if batch, err := other.ClaimOriginal(ctx, botID); err != nil || batch != nil {
				t.Fatalf("a second claim for the busy destination was not blocked: %+v %v", batch, err)
			}
		}
		finish := func(worker *distribution.Store, batch *distribution.Batch, targetIDs []int64, during func()) {
			t.Helper()
			called := false
			err := worker.Dispatch(ctx, *batch, distribution.Outcome{}, func(context.Context, distribution.Batch) distribution.Outcome {
				called = true
				if during != nil {
					during()
				}
				return distribution.Outcome{Status: "sent", IDs: targetIDs}
			})
			if err != nil || !called {
				t.Fatalf("claimed delivery did not reach its transport: %v", err)
			}
		}

		first := claim(store, copyRule, 20)
		finish(store, first, []int64{75}, func() {
			separate := claim(other, independent, 19)
			finish(other, separate, []int64{74}, nil)
			assertTargetBlocked()
		})
		queued := claim(other, sameTarget, 19)
		assertTargetBlocked()
		finish(other, queued, []int64{76}, nil)
		finish(store, claim(store, copyRule, 21), []int64{77}, nil)

		secondRelayTarget, err := repo.BindManagedChat(ctx, copyRule.Community, -1001789045605, tenant.ChatTypeChannel, "Second relay target", "")
		if err != nil {
			t.Fatal(err)
		}
		secondRelay := addCopy(secondRelayTarget.ID, copyRule.SourceChat, copyRule.External.Username)
		insert(copyRule, 22, 5, distribution.Content{Kind: "photo", Album: "relay-album", Media: distribution.Media{Unique: "small-photo", Size: 2 << 20}})
		insert(copyRule, 23, 6, distribution.Content{Kind: "video", Album: "relay-album", Media: distribution.Media{Unique: "large-video", Size: 80 << 20}})
		insert(secondRelay, 19, 7, distribution.Content{Kind: "video", Media: distribution.Media{Unique: "another-large-video", Size: 80 << 20}})
		insert(sameTarget, 20, 8, text)
		insert(independent, 20, 9, text)
		claimOrdinary := func(rule distribution.Rule, messageID int64) *distribution.Batch {
			t.Helper()
			batch, err := other.ClaimOriginalWithoutMediaRelay(ctx, botID)
			if err != nil || batch == nil || batch.Rule.ID != rule.ID || len(batch.Items) != 1 || batch.Items[0].SourceID != messageID {
				t.Fatalf("want ordinary claim for rule %s message %d, got %+v (%v)", rule.ID, messageID, batch, err)
			}
			return batch
		}
		finish(other, claimOrdinary(independent, 20), []int64{78}, nil)
		if batch, err := other.ClaimOriginalWithoutMediaRelay(ctx, botID); err != nil || batch != nil {
			t.Fatalf("ordinary claim bypassed a relay at the head of its destination: %+v %v", batch, err)
		}
		album, err := store.ClaimOriginal(ctx, botID)
		if err != nil || album == nil || album.Rule.ID != copyRule.ID || len(album.Items) != 2 ||
			album.Items[0].SourceID != 22 || album.Items[1].SourceID != 23 || !album.UsesOriginalMediaRelay() {
			t.Fatalf("original worker did not obtain the whole relay album: %+v %v", album, err)
		}
		second := claim(other, secondRelay, 19)
		insert(independent, 21, 10, text)
		finish(other, claimOrdinary(independent, 21), []int64{79}, nil)
		if batch, err := other.ClaimOriginalWithoutMediaRelay(ctx, botID); err != nil || batch != nil {
			t.Fatalf("ordinary claim bypassed a working relay at its destination: %+v %v", batch, err)
		}
		finish(store, album, []int64{80, 81}, nil)
		finish(other, claimOrdinary(sameTarget, 20), []int64{82}, nil)
		finish(other, second, []int64{83}, nil)
	})

	t.Run("cross-lane destination heads preserve order", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		other := distribution.New(manager.PlatformDB(), database.DialectMySQL, guard)
		other.UseOriginalUserBot(func() bool { return true })
		addRule := func(target, mode, username string, source int64) distribution.Rule {
			t.Helper()
			rule, err := store.Save(ctx, copyRule.Community, distribution.Rule{
				Target: target, Mode: mode, Delete: "keep", Enabled: true,
				External: &distribution.ExternalSource{ChatID: source, Username: username, UserBot: distribution.OriginalUserBotID},
			})
			if err != nil {
				t.Fatal(err)
			}
			return rule
		}
		nativeSameTarget := addRule(copyRule.Target, "native", "originallaneprimary", -1001789045606)
		copyIndependent := addRule(native.Target, "copy", "originallanefallback", -1001789045607)
		type queued struct {
			rule                distribution.Rule
			sourceID, due, sent int64
		}
		insert := func(item queued) {
			t.Helper()
			payload, err := json.Marshal(distribution.Content{ID: item.sourceID, Kind: "text", Text: "cross-lane fixture"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = raw.ExecContext(ctx, `INSERT INTO forward_message_mappings
				(id,tenant_id,community_id,rule_id,source_chat_id,source_message_id,target_chat_id,
				 bot_id,source_time,source_update,desired_json,applied_json,sync_status,updated_at,due_at)
				VALUES(?,?,?,?,?,?,?,?,1,1,?,'','pending',1,?)`, database.NewUUIDv7Hex(), item.rule.Tenant, item.rule.Community,
				item.rule.ID, item.rule.SourceChat, item.sourceID, item.rule.TargetChat, botID, string(payload), item.due)
			if err != nil {
				t.Fatal(err)
			}
		}
		claim := func(worker *distribution.Store, mode string, ordinaryOnly bool) (*distribution.Batch, error) {
			if mode == "native" {
				return worker.ClaimNative(ctx, botID, distribution.OriginalUserBotID)
			}
			if ordinaryOnly {
				return worker.ClaimOriginalWithoutMediaRelay(ctx, botID)
			}
			return worker.ClaimOriginal(ctx, botID)
		}
		claimItem := func(worker *distribution.Store, item queued, ordinaryOnly bool) *distribution.Batch {
			t.Helper()
			batch, err := claim(worker, item.rule.Mode, ordinaryOnly)
			if err != nil || batch == nil || !batch.Publish || batch.Rule.ID != item.rule.ID || len(batch.Items) != 1 || batch.Items[0].SourceID != item.sourceID {
				t.Fatalf("expected %s claim at target %d for source %d: %+v %v", item.rule.Mode, item.rule.TargetChat, item.sourceID, batch, err)
			}
			return batch
		}
		assertBlocked := func(mode string) {
			t.Helper()
			checks := []bool{false}
			if mode == "copy" {
				checks = append(checks, true)
			}
			for _, ordinaryOnly := range checks {
				if batch, err := claim(other, mode, ordinaryOnly); err != nil || batch != nil {
					t.Fatalf("%s lane bypassed earlier destination work (without relay=%t): %+v %v", mode, ordinaryOnly, batch, err)
				}
			}
		}
		finish := func(worker *distribution.Store, batch *distribution.Batch, item queued) {
			t.Helper()
			deliver := func(context.Context, distribution.Batch) distribution.Outcome {
				return distribution.Outcome{Status: "sent", IDs: []int64{item.sent}}
			}
			var err error
			if item.rule.Mode == "native" {
				err = worker.DispatchNative(ctx, *batch, distribution.Outcome{}, guard, deliver)
			} else {
				err = worker.Dispatch(ctx, *batch, distribution.Outcome{}, deliver)
			}
			if err != nil {
				t.Fatal(err)
			}
			var state string
			var receipt int64
			if err := raw.QueryRowContext(ctx, `SELECT sync_status,target_message_id FROM forward_message_mappings
				WHERE tenant_id=? AND rule_id=? AND source_message_id=?`, item.rule.Tenant, item.rule.ID, item.sourceID).Scan(&state, &receipt); err != nil || state != "sent" || receipt != item.sent {
				t.Fatalf("missing simulated %s receipt for source %d: %s %d %v", item.rule.Mode, item.sourceID, state, receipt, err)
			}
		}
		for _, scenario := range []struct{ head, waiting, independent queued }{
			{queued{nativeSameTarget, 100, 11, 84}, queued{copyRule, 90, 12, 85}, queued{copyIndependent, 110, 13, 86}},
			{queued{copyRule, 91, 14, 87}, queued{nativeSameTarget, 101, 15, 88}, queued{native, 111, 16, 89}},
		} {
			insert(scenario.head)
			insert(scenario.waiting)
			insert(scenario.independent)
			// Ask the later lane first, while the other lane's head is still pending.
			independent := claimItem(other, scenario.independent, scenario.waiting.rule.Mode == "copy")
			finish(other, independent, scenario.independent)
			assertBlocked(scenario.waiting.rule.Mode)
			head := claimItem(store, scenario.head, false)
			assertBlocked(scenario.waiting.rule.Mode)
			finish(store, head, scenario.head)
			waiting := claimItem(other, scenario.waiting, false)
			finish(other, waiting, scenario.waiting)
		}
	})
}
