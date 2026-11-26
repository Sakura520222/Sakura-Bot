// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type forwardingFixture struct {
	mockTransport
	collect func(context.Context, Access, distribution.ReconciliationWork, Peer, replayForwarding) (forwardPage, error)
}

func (f forwardingFixture) ReadForwarding(ctx context.Context, a Access, w distribution.ReconciliationWork, p Peer, read replayForwarding) (forwardPage, error) {
	return f.collect(ctx, a, w, p, read)
}

type forwardingReader struct {
	snapshot func(int64, []int64) mtproto.ChannelSnapshot
	delta    func(int64, int64) mtproto.ChannelChanges
}

func (f forwardingReader) FetchChannelChanges(_ context.Context, channel int64, _ string, pts int64) (mtproto.ChannelChanges, error) {
	return f.delta(channel, pts), nil
}

func (f forwardingReader) FetchChannelSnapshot(_ context.Context, channel int64, _ string, ids []int64) (mtproto.ChannelSnapshot, error) {
	return f.snapshot(channel, ids), nil
}

func exerciseHostedForwarding(t *testing.T, db *sql.DB, cfg *config.Config, first, second *Store, owner, other context.Context, community, account string, target tenant.ManagedChat, session string) {
	t.Helper()
	const rawID int64 = 1234567891
	source := mtproto.ChannelMarkedID(rawID)
	sends := make(chan struct{}, 2)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Chat json.RawMessage `json:"chat_id"`
			Text string          `json:"text"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		switch req.URL.Path {
		case "/bot81:test/getChat":
			if string(body.Chat) != `"@publicfixture"` {
				t.Errorf("wrong public source: %s", body.Chat)
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"type":"channel","title":"Public fixture","username":"publicfixture"}}`, source)
		case "/bot81:test/getChatMember":
			if string(body.Chat) != fmt.Sprint(target.TelegramChatID) {
				t.Errorf("Bot checked membership in a source or another channel: %s", body.Chat)
			}
			fmt.Fprint(w, `{"ok":true,"result":{"status":"administrator","user":{"id":81,"is_bot":true},"can_post_messages":true}}`)
		case "/bot81:test/sendMessage":
			if string(body.Chat) != fmt.Sprint(target.TelegramChatID) || body.Text != "public fixture" {
				t.Errorf("unexpected external delivery: %+v", body)
			}
			sends <- struct{}{}
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":5101}}`)
		default:
			t.Errorf("unexpected Bot API method %s", req.URL.Path)
		}
	}))
	defer api.Close()
	pdb := database.NewPlatformDB(db)
	sender, err := botingress.NewMain(cfg, pdb, database.DialectMySQL, tg.NewDirectBotAPI(tg.WithDirectBaseURL(api.URL)), nil)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := sender.ResolveDistributionSource(owner, "publicfixture")
	if err != nil {
		t.Fatal(err)
	}
	origin.UserBot = account
	dist := sender.Distribution()
	rule, err := dist.Save(owner, community, distribution.Rule{External: &origin, Target: target.ID, Mode: "copy", Delete: "delete", Edits: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if w, err := dist.ClaimUserBotReconciliation(other, 81, account); w != nil || err != nil {
		t.Fatalf("foreign collector claim: %+v %v", w, err)
	}
	if w, err := dist.ClaimReconciliation(owner, 81, distribution.ReconcileSource); w != nil || err != nil {
		t.Fatalf("platform Bot tried to consume the external source: %+v %v", w, err)
	}
	peer := Peer{ID: rawID, Hash: 741852963}
	var calls int
	fake := forwardingFixture{collect: func(c context.Context, a Access, w distribution.ReconciliationWork, previous Peer, read replayForwarding) (forwardPage, error) {
		calls++
		if err := a.Guard(c); err != nil || a.Expected != 1001 || string(a.Session) != session || w.Rule.ID != rule.ID {
			t.Fatalf("external request lost its account or rule boundary: %v", err)
		}
		out := forwardPage{peer: peer, name: "publicfixture", next: a.Session}
		if calls == 1 {
			if previous.Hash != 0 || w.PTS != 0 {
				t.Fatal("new source inherited a cursor or peer")
			}
			out.result = distribution.ReconciliationResult{State: distribution.ReconciliationBackfill, Anchor: &mtproto.ChannelHistoryAnchor{PTS: 100, TopMessageID: 101}, StartAfterID: 100}
			return out, nil
		}
		if previous != peer {
			t.Fatal("another worker lost the encrypted peer")
		}
		reader := forwardingReader{
			snapshot: func(channel int64, ids []int64) mtproto.ChannelSnapshot {
				if channel != source || !slices.Equal(ids, []int64{101}) {
					t.Fatalf("incorrect public channel history window: %d %v", channel, ids)
				}
				msg := &mtproto.IncomingMessage{ChatID: source, ID: 101, IsBroadcast: true, Date: time.Unix(rule.Since+1, 0), Text: "public fixture"}
				return mtproto.ChannelSnapshot{PTS: 101, Messages: []*mtproto.IncomingMessage{msg}}
			},
			delta: func(channel, pts int64) mtproto.ChannelChanges {
				if channel != source || pts != 100 {
					t.Fatalf("incorrect public increment: %d %d", channel, pts)
				}
				return mtproto.ChannelChanges{PTS: 101, Final: true}
			},
		}
		if calls == 6 {
			if _, err := db.Exec(`UPDATE tenant_userbots SET lease_until=0 WHERE id=?`, account); err != nil {
				t.Fatal(err)
			}
			out.result = distribution.ReconciliationResult{
				State: distribution.ReconciliationCurrent, PTS: 102, Changes: []distribution.ReconciliationChange{
					{Content: distribution.Content{ID: 101, SourcePTS: 102, Kind: "text", Published: rule.Since + 1, Changed: rule.Since + 2, Text: "stale collector"}},
				},
			}
			return out, nil
		}
		var err error
		out.result, err = read(c, reader, "publicfixture")
		return out, err
	}}
	for i := 0; i < 6; i++ {
		if _, err := db.Exec(`UPDATE forward_reconciliation SET due_at=0 WHERE rule_id=? AND side='source'`, rule.ID); err != nil {
			t.Fatal(err)
		}
		worker := second
		if i == 0 {
			worker = first
		}
		if ok, err := worker.Step(t.Context(), fake); err != nil || !ok {
			t.Fatalf("public source step %d: %v %v", i+1, ok, err)
		}
		if i == 1 {
			if worked, err := sender.ProcessDistribution(t.Context()); worked || err != nil {
				t.Fatalf("delivered the public backlog before checkpoint completion: %v %v", worked, err)
			}
		}
		if i == 4 {
			if worked, err := sender.ProcessDistribution(t.Context()); !worked || err != nil {
				t.Fatalf("platform sender did not publish the public message: %v %v", worked, err)
			}
		}
	}
	maps, err := dist.Mappings(owner, community, rule.ID)
	if err != nil || len(maps) != 1 || maps[0].TargetID != 5101 || maps[0].Status != "sent" || len(sends) != 1 {
		t.Fatalf("invalid public delivery receipts: %+v %v", maps, err)
	}
	var pts int64
	var sealed string
	if err = db.QueryRow(`SELECT pts FROM forward_reconciliation WHERE rule_id=? AND side='source'`, rule.ID).Scan(&pts); err != nil || pts != 101 {
		t.Fatalf("expired worker changed the external checkpoint: %d %v", pts, err)
	}
	if err = db.QueryRow(`SELECT peer_box FROM userbot_external_peer_cache WHERE account_id=? AND source_id=?`, account, rule.External.ID).Scan(&sealed); err != nil || strings.Contains(sealed, "741852963") {
		t.Fatalf("external peer cache is not sealed: %v", err)
	}
	if err = dist.Remove(owner, community, rule.ID, rule.Revision); err != nil {
		t.Fatal(err)
	}
}
