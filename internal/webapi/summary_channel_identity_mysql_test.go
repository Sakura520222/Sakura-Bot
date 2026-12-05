// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"slices"
	"strconv"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelidentity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestMySQLSummaryChannelIdentityAfterAliasReassignment(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	manager := &db.Manager{DB: raw}
	if err := manager.InitMainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := raw.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	const tid, cid = tenant.DefaultTenantID, tenant.DefaultCommunityID
	const alias, ref = "reassigned_fixture", "https://t.me/reassigned_fixture"
	const oldChat, newChat int64 = -1000000006481, -1000000006482
	const oldAsset = "01900000000070008000000000000648"
	exec(`INSERT INTO managed_chats(id,tenant_id,community_id,telegram_chat_id) VALUES(?,?,?,?)`, oldAsset, tid, cid, oldChat)
	oldID := strconv.FormatInt(oldChat, 10)
	newID := strconv.FormatInt(newChat, 10)
	save := func(key, body string, chat int64) {
		t.Helper()
		if _, err := manager.SaveSummary(ctx, db.SummaryInsert{ChannelID: key, SummaryText: body, TelegramChatID: chat}); err != nil {
			t.Fatal(err)
		}
	}
	assert := func(channel string, want ...string) {
		t.Helper()
		rows, total, err := manager.ListSummaries(ctx, channel, 20, 0)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, row := range rows {
			got = append(got, row.SummaryText)
		}
		slices.Sort(got)
		slices.Sort(want)
		if total != len(want) || !slices.Equal(got, want) {
			t.Fatalf("%s summaries %v, count %d, want %v", channel, got, total, want)
		}
		stats, err := manager.GetSummaryStats(ctx, channel, 0)
		if err != nil || stats.TotalCount != int64(len(want)) {
			t.Fatalf("%s stats %+v, error %v", channel, stats, err)
		}
	}

	save(ref, "old", oldChat)
	save(ref, "unbound alias", 0)
	assert(ref, "old", "unbound alias") // Legacy lookup before the first map record.
	save("@"+alias, "new", newChat)
	assert(ref) // Neither canonical channel nor earlier raw rows are safely attributable.
	assert("@" + alias)
	exec(`INSERT INTO channel_id_migration_map(tenant_id,legacy_key,username_alias,telegram_chat_id,status,source)
		VALUES(?,?,?,?,'identified','owner_confirmed')`, tid, ref, alias, newChat)
	assert(ref, "new")
	assert("@"+alias, "new")

	save(oldID, "contradictory numeric text", newChat)
	exec(`INSERT INTO summaries(tenant_id,community_id,channel_id,summary_text) VALUES(?,?,?,'unbound numeric')`, tid, cid, oldID)
	exec(`INSERT INTO summaries(tenant_id,community_id,channel_id,summary_text,managed_chat_id) VALUES(?,?,?,'partial',?)`, tid, cid, ref, oldAsset)
	assert(oldID, "old", "partial", "unbound numeric")
	assert(newID, "contradictory numeric text", "new")
	assert(ref, "contradictory numeric text", "new")

	exec(`UPDATE channel_id_migration_map SET status='conflict' WHERE tenant_id=? AND legacy_key=?`, tid, ref)
	assert(ref)
	assert(newID, "contradictory numeric text", "new")

	const invite = "https://t.me/+fixture-private-reference"
	const differentInvite = "https://t.me/+Fixture-private-reference"
	save(invite, "private old", oldChat)
	assert(invite, "private old")
	assert(differentInvite)
	save(invite, "private new", newChat)
	assert(invite)
	exec(`INSERT INTO channel_id_migration_map(tenant_id,legacy_key,username_alias,telegram_chat_id,status,source)
		VALUES(?,?,'',?,'identified','owner_confirmed')`, tid, channelidentity.MapKey(invite), newChat)
	assert(invite, "private new")
	assert(differentInvite)
}
