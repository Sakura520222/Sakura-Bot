// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLOriginalVideoRetryFiltersBeforeTransfer(t *testing.T) {
	raw := isolatedMySQLWikiStore(t).DB
	ctx := tenant.WithContext(t.Context(), tenant.DefaultSelfHostedContext("operator", "en-US"))
	manager := &db.Manager{DB: raw}
	if err := manager.InitMainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	repo := tenantstore.NewRepository(manager.PlatformDB())
	store := distribution.New(manager.PlatformDB(), database.DialectMySQL, func(context.Context, *database.TenantTx) error { return nil })
	store.UseOriginalUserBot(func() bool { return true })
	store.EnableOriginalMediaRelay()

	const bot int64 = 81
	const videoSize int64 = 83836544
	now := time.Now().Unix()
	content := distribution.Content{ID: 40549, Kind: "video", Text: "[ZZZ FES]\nAstra Yao new song", Changed: now, Published: now,
		Media: distribution.Media{Unique: "fixture-video", Size: videoSize}, OriginKnown: true}
	payload, err := json.Marshal(content)
	if err != nil {
		t.Fatal(err)
	}
	rules := make([]distribution.Rule, 0, 3)
	for i, word := range []string{"ZZZ", "GI", "HSR"} {
		dst, err := repo.BindManagedChat(ctx, tenant.DefaultCommunityID, int64(-1001789045601-i), tenant.ChatTypeChannel, "Target", "")
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.Save(ctx, tenant.DefaultCommunityID, distribution.Rule{
			Target: dst.ID, Mode: "copy", Delete: "keep", Enabled: true,
			External: &distribution.ExternalSource{ChatID: -1001789045600, Username: "originalfixture", UserBot: distribution.OriginalUserBotID},
			Filters:  &distribution.RuleFilters{Keywords: []string{word}},
		})
		if err != nil {
			t.Fatal(err)
		}
		id := database.NewUUIDv7Hex()
		_, err = raw.ExecContext(ctx, `INSERT INTO forward_message_mappings
			(id,tenant_id,community_id,rule_id,source_chat_id,source_message_id,target_chat_id,
			bot_id,source_time,source_update,desired_json,applied_json,sync_status,reason_code,updated_at,media_pending)
			VALUES(?,?,?,?,?,?,?,?,?,1,?,'','blocked','external_media_too_large',1,FALSE)`,
			id, rule.Tenant, rule.Community, rule.ID, rule.SourceChat, content.ID, rule.TargetChat, bot, now, string(payload))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Retry(ctx, rule.Community, rule.ID, id); err != nil {
			t.Fatal(err)
		}
		rules = append(rules, rule)
	}
	for range rules {
		work, err := store.NextExternalMedia(ctx, distribution.OriginalUserBotID, bot)
		if err != nil || work != nil {
			t.Fatalf("oversized attachment entered the Bot API staging path: %+v, %v", work, err)
		}
	}
	for _, rule := range rules[1:] {
		rows, err := store.Mappings(ctx, rule.Community, rule.ID)
		if err != nil || len(rows) != 1 || rows[0].Status != "blocked" || rows[0].Reason != "filter_keywords" || rows[0].TargetID != 0 {
			t.Fatalf("keyword mismatch was not recorded before media collection: %+v, %v", rows, err)
		}
	}
	batch, err := store.ClaimOriginal(ctx, bot)
	if err != nil || batch == nil || batch.Rule.ID != rules[0].ID || !batch.UsesOriginalMediaRelay() {
		t.Fatalf("matching video was not routed to the original MTProto sender: %+v, %v", batch, err)
	}
	if err := store.Dispatch(ctx, *batch, distribution.Outcome{}, func(_ context.Context, b distribution.Batch) distribution.Outcome {
		return distribution.Outcome{Status: "sent", IDs: []int64{900}, Applied: []distribution.Content{b.Items[0].Desired}}
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := store.Mappings(ctx, rules[0].Community, rules[0].ID)
	if err != nil || len(rows) != 1 || rows[0].Status != "sent" || rows[0].TargetID != 900 || rows[0].Applied.Media.Size != videoSize {
		t.Fatalf("the matching video receipt was lost: %+v, %v", rows, err)
	}

	groupRule := rules[0]
	for i, text := range []string{"", "[ZZZ FES]"} {
		item := content
		item.ID, item.Album, item.Text = int64(40550+i), "128", text
		if i == 1 {
			item.Kind, item.Media.Size, item.Media.Unique = "photo", 2<<20, "fixture-photo"
		}
		data, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		_, err = raw.ExecContext(ctx, `INSERT INTO forward_message_mappings
			(id,tenant_id,community_id,rule_id,source_chat_id,source_message_id,source_grouped_id,target_chat_id,
			bot_id,source_time,source_update,desired_json,applied_json,sync_status,reason_code,updated_at,media_pending)
			VALUES(?,?,?,?,?,?,?,?,?,?,2,?,'','pending','external_media_waiting',1,TRUE)`,
			database.NewUUIDv7Hex(), groupRule.Tenant, groupRule.Community, groupRule.ID, groupRule.SourceChat,
			item.ID, item.Album, groupRule.TargetChat, bot, now, string(data))
		if err != nil {
			t.Fatal(err)
		}
	}
	work, err := store.NextExternalMedia(ctx, distribution.OriginalUserBotID, bot)
	if err != nil || work != nil {
		t.Fatalf("oversized album reached multipart staging: %+v, %v", work, err)
	}
	group, err := store.ClaimOriginal(ctx, bot)
	if err != nil || group == nil || len(group.Items) != 2 || group.FilterSource().Status != "" || !group.UsesOriginalMediaRelay() {
		t.Fatalf("the later album caption did not qualify the whole album: %+v, %v", group, err)
	}
	if valid, err := store.RenewMediaPreparation(ctx, *group); err != nil || !valid {
		t.Fatalf("could not renew the upload preparation lease: %t %v", valid, err)
	}
}
