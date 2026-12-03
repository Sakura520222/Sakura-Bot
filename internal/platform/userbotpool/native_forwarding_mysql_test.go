// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	botapi "github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

type nativeWorkerFixture struct {
	mockTransport
	client     func() *mtproto.Client
	expected   string
	targetSeen func(Peer)
}

func (f nativeWorkerFixture) PublishNativeForward(ctx context.Context, a Access, b distribution.Batch, src, dst Peer) (nativeForwardResult, error) {
	if a.Expected != 1001 || string(a.Session) != f.expected || a.Guard(ctx) != nil {
		return nativeForwardResult{}, ErrMismatch
	}
	f.targetSeen(dst)
	result, err := publishNativeOnClient(ctx, f.client(), b, src, dst)
	if err == nil {
		result.account.next = a.Session
	}
	return result, err
}

func exerciseHostedNative(t *testing.T, db *sql.DB, cfg *config.Config, first, second *Store, owner, foreign context.Context, community, account string, target tenant.ManagedChat, session string) {
	t.Helper()
	const sourceRaw, sourceHash, targetHash int64 = 1234567893, 71152, 18290
	const updatedCaption = "permit the updated album"
	sourceID := mtproto.ChannelMarkedID(sourceRaw)
	_, targetRaw := mtproto.ParseMarkedPeerID(target.TelegramChatID)
	src := &tg.Channel{ID: sourceRaw, Broadcast: true, Title: "Public fixture", Photo: &tg.ChatPhotoEmpty{}}
	src.SetUsername("nativefixture")
	src.SetAccessHash(sourceHash)
	dst := &tg.Channel{ID: targetRaw, Broadcast: true, Title: "Private fixture", Photo: &tg.ChatPhotoEmpty{}}
	dst.SetAccessHash(targetHash)
	source, received := make(map[int]*tg.Message), make(map[int]*tg.Message)
	dialogs, forwards, markers := 0, 0, 0
	currentTarget := false
	lostReceipt := false
	var cancelSourceRead context.CancelFunc
	var idsUsed []int64
	clientFor := func(user int64) *mtproto.Client {
		return mtproto.NewClientFromTG(tg.NewClient(telegram.InvokeFunc(func(ctx context.Context, input bin.Encoder, out bin.Decoder) error {
			switch req := input.(type) {
			case *tg.MessagesGetDialogsRequest:
				dialogs++
				out.(*tg.MessagesDialogsBox).Dialogs = &tg.MessagesDialogs{Chats: []tg.ChatClass{dst}}
			case *tg.ContactsResolveUsernameRequest:
				if req.Username != "nativefixture" {
					return fmt.Errorf("unexpected native source handle")
				}
				*out.(*tg.ContactsResolvedPeer) = tg.ContactsResolvedPeer{Peer: &tg.PeerChannel{ChannelID: sourceRaw}, Chats: []tg.ChatClass{src}}
			case *tg.ChannelsGetChannelsRequest:
				ch, ok := req.ID[0].(*tg.InputChannel)
				if !ok || len(req.ID) != 1 {
					return fmt.Errorf("unexpected channel verification request")
				}
				switch {
				case ch.ChannelID == sourceRaw && ch.AccessHash == sourceHash:
					out.(*tg.MessagesChatsBox).Chats = &tg.MessagesChats{Chats: []tg.ChatClass{src}}
				case ch.ChannelID == targetRaw && ch.AccessHash == targetHash:
					verified := *dst
					verified.SetAdminRights(tg.ChatAdminRights{PostMessages: currentTarget})
					out.(*tg.MessagesChatsBox).Chats = &tg.MessagesChats{Chats: []tg.ChatClass{&verified}}
				default:
					return fmt.Errorf("verified an unrelated channel")
				}
			case *tg.ChannelsGetMessagesRequest:
				ch := req.Channel.(*tg.InputChannel)
				posts := source
				if ch.ChannelID == targetRaw {
					posts = received
				} else if ch.ChannelID != sourceRaw {
					return fmt.Errorf("requested a snapshot for an unrelated channel")
				}
				result := &tg.MessagesChannelMessages{Pts: 500, Chats: []tg.ChatClass{src, dst}}
				for _, input := range req.ID {
					id := input.(*tg.InputMessageID).ID
					if m := posts[id]; m != nil {
						result.Messages = append(result.Messages, m)
					} else {
						result.Messages = append(result.Messages, &tg.MessageEmpty{ID: id})
					}
				}
				out.(*tg.MessagesMessagesBox).Messages = result
				if ch.ChannelID == sourceRaw && cancelSourceRead != nil {
					cancelSourceRead()
				}
			case *tg.MessagesForwardMessagesRequest:
				forwards++
				from := req.FromPeer.(*tg.InputPeerChannel)
				to := req.ToPeer.(*tg.InputPeerChannel)
				if from.ChannelID != sourceRaw || to.ChannelID != targetRaw || req.DropAuthor || req.DropMediaCaptions ||
					len(req.ID) != len(req.RandomID) {
					return fmt.Errorf("forward lost its bound peers or original attribution")
				}
				idsUsed = append(idsUsed, req.RandomID...)
				if lostReceipt {
					return context.DeadlineExceeded
				}
				var updates []tg.UpdateClass
				for i := len(req.ID) - 1; i >= 0; i-- {
					original := source[req.ID[i]]
					if original.ID == 16 && original.Message != updatedCaption {
						return fmt.Errorf("native forward used caption %q, want %q", original.Message, updatedCaption)
					}
					forward := *original
					forward.ID, forward.PeerID, forward.Date = 1000+original.ID, &tg.PeerChannel{ChannelID: targetRaw}, original.Date+120
					origin, exists := original.GetFwdFrom()
					if !exists {
						origin = tg.MessageFwdHeader{Date: original.Date, FromID: &tg.PeerChannel{ChannelID: sourceRaw}, ChannelPost: original.ID}
					}
					forward.SetFwdFrom(origin)
					received[forward.ID] = &forward
					updates = append(updates, &tg.UpdateNewChannelMessage{Message: &forward}, &tg.UpdateMessageID{ID: forward.ID, RandomID: req.RandomID[i]})
				}
				out.(*tg.UpdatesBox).Updates = &tg.Updates{Updates: updates, Chats: []tg.ChatClass{src, dst}}
			default:
				return fmt.Errorf("native dispatch requested an unexpected RPC %T", input)
			}
			return nil
		})), mtproto.WithSelf(user, ""))
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Chat  json.RawMessage `json:"chat_id"`
			Reply struct {
				ID    int64 `json:"message_id"`
				Allow bool  `json:"allow_sending_without_reply"`
			} `json:"reply_parameters"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		switch req.URL.Path {
		case "/bot81:test/getChat":
			switch string(body.Chat) {
			case `"@nativefixture"`:
				fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"type":"channel","title":"Fixture","username":"nativefixture"}}`, sourceID)
			case fmt.Sprint(target.TelegramChatID):
				fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"type":"channel","title":"Private target"}}`, target.TelegramChatID)
			default:
				t.Errorf("Bot accessed another chat")
			}
		case "/bot81:test/getChatMember":
			if string(body.Chat) != fmt.Sprint(target.TelegramChatID) {
				t.Errorf("Bot checked unrelated permissions")
			}
			fmt.Fprint(w, `{"ok":true,"result":{"status":"administrator","user":{"id":81,"is_bot":true},"can_post_messages":true}}`)
		case "/bot81:test/sendMessage":
			markers++
			if string(body.Chat) != fmt.Sprint(target.TelegramChatID) || body.Reply.ID != 1011 || body.Reply.Allow {
				t.Errorf("native deletion marker was detached from its original post: %+v", body)
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":1550,"date":1760000000,"text":"source notice","chat":{"id":%d},"reply_to_message":{"message_id":1011}}}`, target.TelegramChatID)
		default:
			t.Errorf("Bot attempted a foreign or non-marker operation: %s", req.URL.Path)
		}
	}))
	defer api.Close()
	sender, err := botingress.NewMain(cfg, database.NewPlatformDB(db), database.DialectMySQL, botapi.NewDirectBotAPI(botapi.WithDirectBaseURL(api.URL)), nil)
	if err != nil {
		t.Fatal(err)
	}
	observation := clientFor(81)
	observation.Peers().ApplyUsersChats(nil, []tg.ChatClass{dst})
	sender.UseDistributionTargetReader(observation)
	origin, err := sender.ResolveDistributionSource(owner, "nativefixture")
	if err != nil {
		t.Fatal(err)
	}
	origin.UserBot = account
	dist := sender.Distribution()
	rule, err := dist.Save(owner, community, distribution.Rule{External: &origin, Target: target.ID, Mode: "native", Delete: "mark", Edits: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	anchor := int(rule.Since + 1)
	makeSource := func(id int, text string, group bool) *tg.Message {
		m := &tg.Message{ID: id, PeerID: &tg.PeerChannel{ChannelID: sourceRaw}, Date: anchor, Post: true, Message: text}
		if group {
			m.SetGroupedID(500)
			m.SetMedia(&tg.MessageMediaPhoto{Photo: &tg.Photo{ID: int64(700 + id), DCID: 2}})
		}
		return m
	}
	source[11], source[12], source[13], source[14] = makeSource(11, "first", true), makeSource(12, "second", true), makeSource(13, "uncertain", false), makeSource(14, "protected", false)
	source[12].SetFwdFrom(tg.MessageFwdHeader{FromID: &tg.PeerChannel{ChannelID: sourceRaw + 100}, ChannelPost: 608, Date: anchor - 20})
	source[14].Noforwards = true
	publish := func(pts int64, changes ...distribution.ReconciliationChange) {
		t.Helper()
		if _, err := db.Exec(`UPDATE forward_reconciliation SET due_at=0 WHERE rule_id=? AND side='source'`, rule.ID); err != nil {
			t.Fatal(err)
		}
		work, err := dist.ClaimUserBotReconciliation(owner, 81, account)
		if err != nil || work == nil {
			t.Fatalf("claim source batch %+v %v", work, err)
		}
		if err = dist.FinishCollected(owner, *work, distribution.ReconciliationResult{State: distribution.ReconciliationCurrent, PTS: pts, Delay: time.Hour, Changes: changes},
			func(context.Context, *database.TenantTx) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`UPDATE forward_message_mappings SET due_at=0 WHERE rule_id=? AND sync_status='pending'`, rule.ID); err != nil {
			t.Fatal(err)
		}
	}
	change := func(id, pts int64, kind, text string, album string) distribution.ReconciliationChange {
		return distribution.ReconciliationChange{Content: distribution.Content{ID: id, Published: int64(anchor), Changed: int64(anchor) + pts,
			Kind: kind, Text: text, Album: album, SourcePTS: pts, Media: distribution.Media{Unique: fmt.Sprint(700 + id)}}}
	}
	mapping := func(id int64) distribution.Mapping {
		t.Helper()
		rows, err := dist.Mappings(owner, community, rule.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range rows {
			if m.SourceID == id {
				return m
			}
		}
		t.Fatal("native mapping missing")
		return distribution.Mapping{}
	}
	var cache Peer
	fixture := nativeWorkerFixture{client: func() *mtproto.Client { return clientFor(1001) }, expected: session,
		targetSeen: func(p Peer) { cache = p }}
	step := func(worker *Store, want bool) {
		t.Helper()
		if worked, err := worker.Step(t.Context(), fixture); err != nil || worked != want {
			t.Fatalf("native Worker step = %v %v, want %v", worked, err, want)
		}
	}
	publish(100, change(11, 100, "photo", "first", "500"), change(12, 100, "photo", "second", "500"))
	if b, err := dist.ClaimNative(foreign, 81, account); b != nil || err != nil {
		t.Fatalf("native job crossed tenant scope %+v %v", b, err)
	}
	if b, err := dist.Claim(t.Context(), 81); b != nil || err != nil {
		t.Fatalf("main Bot acquired initial native delivery %+v %v", b, err)
	}
	step(first, true)
	if m := mapping(11); m.Status != "blocked" || m.Reason != "native_target_rights" || forwards != 0 {
		t.Fatalf("native publish happened without target rights: %+v (%d)", m, forwards)
	}
	currentTarget = true
	if err := dist.Retry(owner, community, rule.ID, mapping(11).ID); err != nil {
		t.Fatal(err)
	}
	step(first, true)
	a, b := mapping(11), mapping(12)
	if a.TargetID != 1011 || b.TargetID != 1012 || a.Status != "sent" || b.Status != "sent" ||
		a.Applied.Forward == nil || a.Applied.Forward.Peer != sourceID ||
		b.Applied.Forward == nil || b.Applied.Forward.Peer != mtproto.ChannelMarkedID(sourceRaw+100) ||
		forwards != 1 || dialogs < 1 || !slices.Equal(idsUsed, []int64{nativeRandomID(a.ID), nativeRandomID(b.ID)}) {
		t.Fatalf("native album mapping or provenance lost: %+v %+v", a, b)
	}
	publish(101, change(11, 101, "photo", "edited", "500"))
	if ok, err := sender.ProcessDistribution(t.Context()); err != nil || !ok {
		t.Fatalf("native edit history step %v %v", ok, err)
	}
	if m := mapping(11); m.Status != "blocked" || m.Reason != "native_edit_unsupported" || forwards != 1 {
		t.Fatalf("native source editing overwrote original: %+v", m)
	}
	publish(102, distribution.ReconciliationChange{Content: distribution.Content{ID: 11}, Deleted: true})
	for range 6 {
		if _, err := db.Exec(`UPDATE forward_message_mappings SET due_at=0 WHERE rule_id=? AND sync_status='pending'`, rule.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := sender.ProcessDistribution(t.Context()); err != nil {
			t.Fatal(err)
		}
		if mapping(11).Status == "marked" {
			break
		}
		time.Sleep(time.Second)
	}
	if m := mapping(11); m.Status != "marked" || m.TargetID != 1011 || markers != 1 {
		t.Fatalf("native deletion marker did not preserve forwarded target: %+v", m)
	}
	publish(103, change(13, 103, "text", "uncertain", ""))
	lostReceipt = true
	dialogsBefore := dialogs
	step(second, true)
	if cache != (Peer{ID: targetRaw, Hash: targetHash}) || dialogs != dialogsBefore || forwards != 2 {
		t.Fatal("a replacement Worker did not reuse its authorized private target peer")
	}
	if m := mapping(13); m.Status != "unknown" || !errors.Is(dist.Retry(owner, community, rule.ID, m.ID), distribution.ErrConflict) {
		t.Fatalf("lost native receipt was eligible for an unsafe retry: %+v", m)
	}
	publish(104, change(14, 104, "text", "protected", ""))
	lostReceipt = false
	step(second, true)
	if m := mapping(14); m.Status != "blocked" || m.Reason != "protected_content" || forwards != 2 {
		t.Fatalf("new source protection was ignored: %+v", m)
	}
	step(second, false)
	if err := dist.Remove(owner, community, rule.ID, rule.Revision); err != nil {
		t.Fatal(err)
	}

	rule, err = dist.Save(owner, community, distribution.Rule{
		External: &origin, Target: target.ID, Mode: "native", Delete: "mark", Enabled: true,
		Filters: &distribution.RuleFilters{Keywords: []string{"permit"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	anchor = int(rule.Since + 1)
	source[15], source[16] = makeSource(15, "first image", true), makeSource(16, "permit this album", true)
	publishSnapshot := func(pts int64) {
		t.Helper()
		posts, err := nativeSourcePosts(t.Context(), clientFor(1001), sourceID, "nativefixture", []int64{15, 16})
		if err != nil {
			t.Fatal(err)
		}
		var changes []distribution.ReconciliationChange
		for _, id := range []int64{15, 16} {
			content := posts[id]
			content.SourcePTS = pts
			changes = append(changes, distribution.ReconciliationChange{Content: content})
		}
		publish(pts, changes...)
	}
	publishSnapshot(105)
	// A same-second edit removes the only qualifying caption before the collector sees it.
	source[16].Message = "caption removed"
	source[16].SetEditDate(anchor)
	forwardsBefore := forwards
	step(second, true)
	for _, id := range []int64{15, 16} {
		if m := mapping(id); m.Status != "pending" || m.Reason != "review_source_changed" || m.TargetID != 0 || forwards != forwardsBefore {
			t.Fatalf("stale album reached Telegram or was permanently blocked: %+v, forwards=%d", m, forwards)
		}
	}

	source[16].Message = updatedCaption
	source[16].SetEditDate(anchor + 1)
	publishSnapshot(106)
	ctx, cancel := context.WithCancel(t.Context())
	cancelSourceRead = cancel
	result, err := publishNativeOnClient(ctx, clientFor(1001), distribution.Batch{
		Rule: rule, Publish: true, Items: []distribution.Mapping{mapping(15), mapping(16)},
	}, Peer{}, Peer{})
	cancelSourceRead = nil
	cancel()
	if !errors.Is(err, context.Canceled) || result.attempted || forwards != forwardsBefore {
		t.Fatalf("cancelled snapshot led to a send attempt: %+v, %v", result, err)
	}
	step(second, true)
	if a, b := mapping(15), mapping(16); a.Status != "sent" || a.TargetID != 1015 || b.Status != "sent" ||
		b.TargetID != 1016 || forwards != forwardsBefore+1 {
		t.Fatalf("updated qualifying album did not send exactly once: %+v %+v, forwards=%d", a, b, forwards)
	}
	if err := dist.Remove(owner, community, rule.ID, rule.Revision); err != nil {
		t.Fatal(err)
	}
}
