// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"errors"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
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
