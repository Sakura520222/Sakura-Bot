// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/gotd/td/fileid"
	"github.com/gotd/td/tg"
)

func TestTargetContentConflictNormalizesTelegramTransports(t *testing.T) {
	file, err := fileid.EncodeFileID(fileid.FromDocument(&tg.Document{ID: 91, DCID: 2, AccessHash: 123}))
	if err != nil {
		t.Fatal(err)
	}
	applied := Content{Kind: "document", Text: "Alice OK", Media: Media{File: file, Unique: "bot-api-id"},
		Entities: []models.MessageEntity{
			{Type: "bold", Offset: 6, Length: 2},
			{Type: "text_mention", Offset: 0, Length: 5, User: &models.User{ID: 71, FirstName: "Alice"}},
		}}
	observed := Content{Kind: "document", Text: "Alice OK", Media: Media{Unique: "91"},
		Entities: []models.MessageEntity{
			{Type: "text_mention", Offset: 0, Length: 5, User: &models.User{ID: 71}},
			{Type: "bold", Offset: 6, Length: 2},
		}}
	if reason := TargetContentConflict(applied, observed); reason != "" {
		t.Fatalf("unchanged document across transports: %s", reason)
	}
	observed.Media.Unique = "92"
	if reason := TargetContentConflict(applied, observed); reason != TargetChanged {
		t.Fatalf("replacement target media: %s", reason)
	}
	observed.Media.Unique = "91"
	observed.Entities[0].User.ID = 72
	if reason := TargetContentConflict(applied, observed); reason != TargetChanged {
		t.Fatalf("edited target entity: %s", reason)
	}
	observed.Protected = true
	if reason := TargetContentConflict(applied, observed); reason != TargetUnverified {
		t.Fatalf("protected target snapshot: %s", reason)
	}
}

func TestTargetContentConflictIgnoresInferredMarkupAndChecksCaptionPresentation(t *testing.T) {
	applied := Content{Kind: "photo", Text: "#tag", Media: Media{Unique: "91"},
		Entities: []models.MessageEntity{{Type: "hashtag", Offset: 0, Length: 4}}}
	observed := Content{Kind: "photo", Text: "#tag", Media: Media{Unique: "91"}}
	if reason := TargetContentConflict(applied, observed); reason != "" {
		t.Fatalf("implicit markup changed the comparison: %s", reason)
	}
	observed.CaptionAbove = true
	if reason := TargetContentConflict(applied, observed); reason != TargetChanged {
		t.Fatalf("operator moved the caption: %s", reason)
	}
}

func TestReviewedNativeSourceRequiresTheSameVersionAndMedia(t *testing.T) {
	file, err := fileid.EncodeFileID(fileid.FromDocument(&tg.Document{ID: 91, DCID: 2, AccessHash: 123}))
	if err != nil {
		t.Fatal(err)
	}
	mapping := Mapping{SourceID: 7, Changed: 1234, Desired: Content{Kind: "document", Text: "Reviewed caption", Media: Media{File: file, Unique: "bot-file"}}}
	observed := Content{ID: 7, Changed: 1234, Kind: "document", Text: "Reviewed caption", Media: Media{Unique: "91"}}
	if !mapping.MatchesReviewedSource(observed) {
		t.Fatal("same source version across transports was rejected")
	}
	changedVersion, changedMedia, protected := observed, observed, observed
	changedVersion.Changed++
	changedMedia.Media.Unique = "92"
	protected.Protected = true
	for _, newSource := range []Content{changedVersion, changedMedia, protected} {
		if mapping.MatchesReviewedSource(newSource) {
			t.Fatalf("changed source matched an earlier review: %+v", newSource)
		}
	}
}
