// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mainbot

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestInPlaceLegacyOwnership(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"channels":["https://t.me/OldNews","-10022222"],"summary_schedules":{"-10099999":{"enabled":true,"cron":"0 2 * * *"}},"forwarding":{"enabled":true,"rules":[{"source_channel":"@ExternalFeed","target_channel":"-10033333"}]},"sakura_guard":{"groups":{"-9823":{"enabled":true}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(filepath.Join(tmp, ".env"), cfgPath)
	foreign := int64(-10044444)
	defaultBound := int64(-10055555)
	wikiID := int64(-10077777)
	owners := map[int64]*tenant.ManagedChat{foreign: {ID: "foreign", TenantID: "other", Enabled: true, ChatType: tenant.ChatTypeChannel}, defaultBound: {TenantID: tenant.DefaultTenantID, Enabled: true}}
	lookup := func(_ context.Context, id int64) (*tenant.ManagedChat, error) {
		if id == -17 {
			return nil, errors.New("offline")
		}
		if c := owners[id]; c != nil {
			return c, nil
		}
		return nil, tenantstore.ErrNotFound
	}
	g := &legacyOwnership{owner: lookup, wiki: func(_ context.Context, id int64) (bool, error) { return id == wikiID, nil }, discussions: map[int64]legacyLink{}}
	g.refresh(cfg)
	g.observe(-10011111, "OldNews")
	g.observe(-10012121, "ExternalFeed")
	for _, id := range []int64{-10011111, -10022222, -10033333, -10012121, -9823, defaultBound, wikiID} {
		if !g.allow(ctx, id) {
			t.Errorf("legacy allowlist lost %d", id)
		}
	}
	if g.allow(ctx, foreign) || g.allow(ctx, -17) || g.allow(ctx, -9) || g.allow(ctx, 0) {
		t.Fatal("unknown or foreign chats passed")
	}
	g.link(ctx, -10011111, -10013131)
	if !g.allow(ctx, -10013131) {
		t.Fatal("configured discussion missed")
	}
	// An existing tenant binding always supersedes a legacy username, even during a transient DB outage.
	owners[-10011111] = &tenant.ManagedChat{ID: "rebound", TenantID: "new", Enabled: true, ChatType: tenant.ChatTypeChannel}
	if g.allow(ctx, -10011111) || g.allow(ctx, -10013131) {
		t.Fatal("reassigned channel or its discussion leaked through legacy scope")
	}
	owners[defaultBound].Enabled = false
	if g.allow(ctx, defaultBound) {
		t.Fatal("disabled default binding was accepted")
	}
	k := channelKnowledgeEvents{legacy: g, resolve: lookup, saas: true, logger: slog.Default()}
	m := &mtproto.IncomingMessage{ChatID: -10012121, IsBroadcast: true, ChannelPTS: 2, ID: 3, Date: time.Now()}
	if !k.message(ctx, m, true, false) || !k.message(ctx, m, false, true) || !k.deleted(ctx, mtproto.DeletedMessagesEvent{ChannelID: 12121, ChatID: m.ChatID}, false) {
		t.Fatal("configured legacy source lost updates")
	}
	owners[-9823] = &tenant.ManagedChat{TenantID: "other", ChatType: tenant.ChatTypeGroup, Enabled: true}
	if k.message(ctx, &mtproto.IncomingMessage{ChatID: -9823, IsBasicGroup: true}, true, false) {
		t.Fatal("basic group bypass")
	}
	guardAPI := g.guardOps(nil)
	if err := guardAPI.Ban(ctx, -9823, 1); !errors.Is(err, errLegacyScope) {
		t.Fatal("legacy Guard could act on foreign group")
	}
	gSvc := guard.NewService(nil, nil, nil, nil, slog.Default(), guard.WithChatScope(g.allow))
	if gSvc.Authorized(ctx, 1, -9823) {
		t.Fatal("legacy Guard allowed foreign group")
	}
}

type checkedLegacyClient struct {
	mtproto.Messenger
	sent    int
	history int
}

func (c *checkedLegacyClient) SendLongMessage(_ context.Context, _ any, _ string, _ mtproto.SendOptions) ([]int, error) {
	c.sent++
	return []int{1}, nil
}
func (c *checkedLegacyClient) FetchChannelHistory(_ context.Context, ref string, _ time.Time, _ map[int]bool) ([]*mtproto.IncomingMessage, *mtproto.ChannelInfo, error) {
	id, _ := strconv.ParseInt(ref, 10, 64)
	c.history++
	return nil, &mtproto.ChannelInfo{MarkedID: id}, nil
}
func TestLegacyExecutionRechecksBothEnds(t *testing.T) {
	ctx := t.Context()
	src, dst := int64(-10022222), int64(-10033333)
	owned := map[int64]string{}
	g := &legacyOwnership{ids: map[int64]bool{src: true, dst: true}, aliases: map[string]int64{"source": src, "target": dst}, owner: func(_ context.Context, id int64) (*tenant.ManagedChat, error) {
		if tid := owned[id]; tid != "" {
			return &tenant.ManagedChat{TenantID: tid, Enabled: true}, nil
		}
		return nil, tenantstore.ErrNotFound
	}}
	raw := &checkedLegacyClient{}
	client := g.wrap(raw)
	scoped := g.source(ctx, src)
	if _, _, err := client.FetchChannelHistory(ctx, "@source", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := client.SendLongMessage(scoped, "@target", "fixture", mtproto.SendOptions{}); err != nil {
		t.Fatal(err)
	}
	owned[dst] = "foreign"
	if _, err := client.SendLongMessage(scoped, "@target", "fixture", mtproto.SendOptions{}); !errors.Is(err, errLegacyScope) {
		t.Fatal("target reassignment ignored")
	}
	delete(owned, dst)
	owned[src] = "foreign"
	if _, err := client.SendLongMessage(scoped, "@target", "fixture", mtproto.SendOptions{}); !errors.Is(err, errLegacyScope) {
		t.Fatal("source reassignment ignored")
	}
	if _, _, err := client.FetchChannelHistory(ctx, "@source", time.Now(), nil); !errors.Is(err, errLegacyScope) {
		t.Fatal("scheduled history leaked")
	}
	if raw.sent != 1 || raw.history != 1 {
		t.Fatal("unauthorized requests reached Telegram")
	}
}
