// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-telegram/bot/models"
)

type mediaWorkerFixture struct {
	mockTransport
	readMedia func(context.Context, Access, distribution.ExternalMediaWork, Peer) (forwardingMediaPage, error)
}

func (f mediaWorkerFixture) ReadForwardingMedia(ctx context.Context, a Access, w distribution.ExternalMediaWork, p Peer) (forwardingMediaPage, error) {
	return f.readMedia(ctx, a, w, p)
}

func exerciseHostedMedia(t *testing.T, db *sql.DB, cfg *config.Config, first, second *Store, owner, foreign context.Context, community, account string, target tenant.ManagedChat, session string) {
	t.Helper()
	const rawID int64 = 1234567892
	source := mtproto.ChannelMarkedID(rawID)
	targetID := target.TelegramChatID
	objects, err := storage.NewLocalFSStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	media := mediaassets.New(db, database.DialectMySQL, objects, "test-forwarding-local", first.bill)
	first.media, second.media = media, media
	defer func() { first.media, second.media = nil, nil }()
	const photo, video, replacement = "source photo bytes", "source video bytes", "replacement photo bytes"
	fileBodies := map[string]string{"27101": photo, "27102": video, "27103": replacement}
	receipt := func(id int64, kind, file, text string) map[string]any {
		fileInfo := map[string]any{"file_id": file, "file_unique_id": file + "-unique"}
		var media any = fileInfo
		if kind == "photo" {
			media = []any{fileInfo}
		}
		return map[string]any{
			"message_id": id, "date": 1700000000, "chat": map[string]any{"id": targetID, "type": "channel"},
			"caption": text, "media_group_id": "target-group-metadata", kind: media,
		}
	}
	envelope := func(w http.ResponseWriter, result any) {
		if err := json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result}); err != nil {
			t.Error(err)
		}
	}
	sent := make(chan string, 5)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		readJSON := func() map[string]any {
			var body map[string]any
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			return body
		}
		verifyFile := func(field, want string) {
			file, _, err := req.FormFile(field)
			if err != nil {
				t.Error(err)
				return
			}
			defer file.Close()
			data, err := io.ReadAll(file)
			if err != nil || string(data) != want {
				t.Errorf("multipart %s: %q %v", field, data, err)
			}
		}
		switch req.URL.Path {
		case "/bot81:test/getChat":
			if body := readJSON(); body["chat_id"] != "@mediafixture" {
				t.Errorf("public media access queried another source: %v", body)
			}
			envelope(w, map[string]any{"id": source, "type": "channel", "title": "Public gallery", "username": "mediafixture"})
		case "/bot81:test/getChatMember":
			if body := readJSON(); body["chat_id"] != float64(targetID) {
				t.Errorf("unexpected membership query: %v", body)
			}
			envelope(w, map[string]any{"status": "administrator", "user": map[string]any{"id": 81, "is_bot": true}, "can_post_messages": true})
		case "/bot81:test/sendMediaGroup":
			if err := req.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				return
			}
			var group []struct {
				Type, Media, Caption string
				Entities             []any `json:"caption_entities"`
			}
			err := json.Unmarshal([]byte(req.FormValue("media")), &group)
			if err != nil || len(group) != 2 || req.FormValue("chat_id") != fmt.Sprint(targetID) || req.ContentLength <= 0 {
				t.Errorf("invalid album request: %v %v", group, err)
				return
			}
			if group[0].Type != "photo" || group[1].Type != "video" || group[0].Caption != "original" || len(group[0].Entities) != 1 {
				t.Errorf("album order or caption lost: %+v", group)
			}
			verifyFile(strings.TrimPrefix(group[0].Media, "attach://"), photo)
			verifyFile(strings.TrimPrefix(group[1].Media, "attach://"), video)
			sent <- "album"
			envelope(w, []any{receipt(7101, "photo", "target-photo", "original"), receipt(7102, "video", "target-video", "")})
		case "/bot81:test/editMessageCaption":
			if body := readJSON(); body["message_id"] != float64(7101) || body["caption"] != "edited" {
				t.Errorf("incorrect caption edit: %v", body)
			}
			sent <- "caption"
			envelope(w, receipt(7101, "photo", "target-photo", "edited"))
		case "/bot81:test/editMessageMedia":
			if err := req.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				return
			}
			var input struct{ Media, Type string }
			err := json.Unmarshal([]byte(req.FormValue("media")), &input)
			if err != nil || input.Type != "photo" || req.FormValue("message_id") != "7101" {
				t.Errorf("incorrect replacement: %+v %v", input, err)
			}
			verifyFile(strings.TrimPrefix(input.Media, "attach://"), replacement)
			sent <- "replacement"
			envelope(w, receipt(7101, "photo", "target-new-photo", "replaced"))
		default:
			t.Errorf("unexpected media Bot API call %s", req.URL.Path)
		}
	}))
	defer api.Close()
	pdb := database.NewPlatformDB(db)
	sender, err := botingress.NewMain(cfg, pdb, database.DialectMySQL, tg.NewDirectBotAPI(tg.WithDirectBaseURL(api.URL)), nil)
	if err != nil {
		t.Fatal(err)
	}
	sender.UseForwardingMedia(media)
	origin, err := sender.ResolveDistributionSource(owner, "mediafixture")
	if err != nil {
		t.Fatal(err)
	}
	origin.UserBot = account
	dist := sender.Distribution()
	rule, err := dist.Save(owner, community, distribution.Rule{External: &origin, Target: target.ID, Mode: "copy", Delete: "delete", Edits: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	bold := []models.MessageEntity{{Type: "bold", Offset: 0, Length: 8}}
	publish := func(pts int64, contents ...distribution.Content) {
		t.Helper()
		if _, err := db.Exec(`UPDATE forward_reconciliation SET due_at=0 WHERE rule_id=? AND side='source'`, rule.ID); err != nil {
			t.Fatal(err)
		}
		work, err := dist.ClaimUserBotReconciliation(owner, 81, account)
		if err != nil || work == nil {
			t.Fatalf("claim media content: %v %v", work, err)
		}
		var changes []distribution.ReconciliationChange
		for _, c := range contents {
			c.Published, c.Changed, c.SourcePTS = rule.Since+1, rule.Since+pts, pts
			changes = append(changes, distribution.ReconciliationChange{Content: c})
		}
		result := distribution.ReconciliationResult{State: distribution.ReconciliationCurrent, PTS: pts, Delay: time.Hour, Changes: changes}
		if err = dist.FinishCollected(owner, *work, result, func(context.Context, *database.TenantTx) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`UPDATE forward_message_mappings SET due_at=0 WHERE rule_id=?`, rule.ID); err != nil {
			t.Fatal(err)
		}
	}
	photoContent := distribution.Content{ID: 101, Kind: "photo", Text: "original", Entities: bold, Album: "source-album", Media: distribution.Media{Unique: "27101", File: "source-session-reference"}}
	videoContent := distribution.Content{ID: 102, Kind: "video", Album: "source-album", Media: distribution.Media{Unique: "27102"}}
	publish(101, photoContent, videoContent)
	if work, err := dist.NextExternalMedia(foreign, account, 81); err != nil || work != nil {
		t.Fatalf("foreign collector received media: %+v %v", work, err)
	}
	copies := 0
	fake := mediaWorkerFixture{readMedia: func(c context.Context, acc Access, w distribution.ExternalMediaWork, _ Peer) (forwardingMediaPage, error) {
		copies++
		if err := acc.Guard(c); err != nil || string(acc.Session) != session || acc.Expected != 1001 || w.Rule.SourceChat != source ||
			w.Mapping.Desired.Media.File != "" {
			t.Fatalf("collector lost its verified session or attachment boundary: %v", err)
		}
		body, ok := fileBodies[w.Mapping.Desired.Media.Unique]
		if !ok {
			t.Fatal("worker requested another attachment")
		}
		return forwardingMediaPage{
			account:  forwardPage{name: "mediafixture", peer: Peer{ID: rawID, Hash: 555101}, next: acc.Session},
			filename: "gallery.bin", data: []byte(body),
		}, nil
	}}
	collect := func(worker *Store) {
		t.Helper()
		if ok, err := worker.Step(t.Context(), fake); !ok || err != nil {
			t.Fatalf("collect external attachment: %v %v", ok, err)
		}
	}
	blocked := func() {
		t.Helper()
		if worked, err := sender.ProcessDistribution(t.Context()); worked || err != nil {
			t.Fatalf("delivered partial media group: %v %v", worked, err)
		}
	}
	blocked()
	collect(first)
	blocked()
	var activeObject string
	if err := db.QueryRow(`SELECT media_asset FROM forward_message_mappings WHERE rule_id=? AND source_message_id=101`, rule.ID).Scan(&activeObject); err != nil || activeObject == "" {
		t.Fatalf("staged asset missing: %q %v", activeObject, err)
	}
	if _, _, err := media.Download(owner, community, activeObject); !errors.Is(err, mediaassets.ErrNotFound) {
		t.Fatalf("staged media exposed through community downloads: %v", err)
	}
	if _, err := media.ForwardingAsset(foreign, community, activeObject); !errors.Is(err, mediaassets.ErrNotFound) {
		t.Fatalf("foreign sender can read an object: %v", err)
	}
	collect(second)
	deliver := func(want string) {
		t.Helper()
		for range 6 {
			if _, err := db.Exec(`UPDATE forward_message_mappings SET due_at=0 WHERE rule_id=? AND sync_status='pending'`, rule.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := sender.ProcessDistribution(t.Context()); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-sent:
				if got != want {
					t.Fatalf("sent %s instead of %s", got, want)
				}
				return
			default:
			}
			time.Sleep(time.Second)
		}
		t.Fatalf("did not dispatch %s", want)
	}
	deliver("album")
	checkPhoto := func(targetFile, originID string) {
		t.Helper()
		rows, err := dist.Mappings(owner, community, rule.ID)
		if err != nil || len(rows) != 2 {
			t.Fatalf("recorded album %+v %v", rows, err)
		}
		for _, m := range rows {
			if m.MediaAsset != "" || m.MediaPending || m.Status != "sent" {
				t.Fatalf("staged object or unsent entry retained: %+v", m)
			}
			if m.SourceID == 101 && (m.TargetID != 7101 || m.Applied.Media.File != targetFile || m.Applied.Media.Origin != originID) {
				t.Fatalf("recorded the wrong target attachment identity: %+v", m)
			}
		}
	}
	checkPhoto("target-photo", "27101")
	photoContent.Text, photoContent.Entities = "edited", nil
	publish(102, photoContent)
	if work, err := dist.NextExternalMedia(owner, account, 81); err != nil || work != nil {
		t.Fatalf("caption edit restaged the same attachment: %+v %v", work, err)
	}
	deliver("caption")
	checkPhoto("target-photo", "27101")
	photoContent.Text, photoContent.Media.Unique = "replaced", "27103"
	publish(103, photoContent)
	collect(second)
	deliver("replacement")
	checkPhoto("target-new-photo", "27103")
	if copies != 3 {
		t.Fatalf("unexpected attachment transfer count %d", copies)
	}
	tc, err := tenant.RequireContext(owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE media_objects SET due_ms=0 WHERE tenant_id=? AND module=?`, tc.TenantID, storage.ForwardingMediaModule); err != nil {
		t.Fatal(err)
	}
	if err := media.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM media_objects WHERE tenant_id=? AND module=?`, tc.TenantID, storage.ForwardingMediaModule).Scan(&left); err != nil || left != 0 {
		t.Fatalf("sent media occupied tenant storage: %d %v", left, err)
	}
	first.media = nil
	publish(104,
		distribution.Content{ID: 103, Kind: "document", Media: distribution.Media{Unique: "taking-no-storage"}},
		distribution.Content{ID: 104, Kind: "text", Text: "text still continues"},
	)
	collect(first)
	var state, reason string
	err = db.QueryRow(`SELECT sync_status,reason_code FROM forward_message_mappings WHERE rule_id=? AND source_message_id=103`, rule.ID).Scan(&state, &reason)
	if err != nil || state != "failed" || reason != "external_media_storage" || copies != 3 {
		t.Fatalf("missing storage left the queue blocked: %s %s %v", state, reason, err)
	}
	next, err := dist.Claim(t.Context(), 81)
	if err != nil || next == nil || next.Items[0].SourceID != 104 {
		t.Fatalf("missing private storage stalled text delivery: %+v %v", next, err)
	}
	if err := dist.Remove(owner, community, rule.ID, rule.Revision); err != nil {
		t.Fatal(err)
	}
}
