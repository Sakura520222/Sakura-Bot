// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-telegram/bot/models"
)

func TestExternalVideoPublishesStagedFileID(t *testing.T) {
	const target int64 = -1002139925214
	const id = "staged-video-id"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasSuffix(req.URL.Path, "/sendVideo") || !strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
			t.Errorf("video should use stored media rather than multipart: %s %s", req.URL.Path, req.Header.Get("Content-Type"))
			http.Error(w, "unexpected send", http.StatusBadRequest)
			return
		}
		var args struct {
			Chat     int64                  `json:"chat_id"`
			Video    string                 `json:"video"`
			Caption  string                 `json:"caption"`
			Entities []models.MessageEntity `json:"caption_entities"`
		}
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil || args.Chat != target || args.Video != id ||
			args.Caption != "Source [ZZZ FES]" || len(args.Entities) != 1 || args.Entities[0].Type != "text_link" {
			t.Errorf("wrong media or missing caption formatting: %+v %v", args, err)
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":97,"date":1,"chat":{"id":-1002139925214,"type":"channel"},"caption":"Source [ZZZ FES]","video":{"file_id":"ready-video","file_unique_id":"target-video","file_size":83836544}}}`)
	}))
	defer api.Close()
	r := &Runtime{api: tg.NewDirectBotAPI(tg.WithDirectBaseURL(api.URL)), token: "81:fixture"}
	body := distribution.Content{
		Kind: "video", Text: "Source [ZZZ FES]", Media: distribution.Media{Unique: "original-video", Size: 83836544},
		Entities: []models.MessageEntity{{Type: "text_link", Offset: 0, Length: 6, URL: "https://t.me/source/40549"}},
	}
	batch := distribution.Batch{Rule: distribution.Rule{TargetChat: target}, Publish: true, Items: []distribution.Mapping{{SourceID: 40549, Desired: body}}}
	got := r.deliverExternalMedia(t.Context(), batch, nil, map[int64]string{40549: id})
	if got.Status != "sent" || len(got.IDs) != 1 || got.IDs[0] != 97 || got.Applied[0].Media.Origin != body.Media.Unique ||
		got.Applied[0].Media.Size != body.Media.Size {
		t.Fatalf("unexpected delivery receipt: %+v", got)
	}
}
