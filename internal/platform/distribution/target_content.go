// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"cmp"
	"slices"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/go-telegram/bot/models"
	"github.com/gotd/td/fileid"
)

const (
	TargetChanged            = "target_changed"
	TargetRemoved            = "target_removed"
	TargetHistoryUnavailable = "target_history_unavailable"
	TargetUnverified         = "target_unverified"
)

// TargetContentConflict compares the applied content with an authorized snapshot.
// File references, entity ordering and user profile details differ by transport.
func TargetContentConflict(applied, observed Content) string {
	if applied.Kind == "" || observed.Kind == "" || applied.Protected || observed.Protected {
		return TargetUnverified
	}
	if applied.Kind != observed.Kind || applied.Text != observed.Text ||
		!slices.Equal(targetEntities(applied.Entities), targetEntities(observed.Entities)) {
		return TargetChanged
	}
	if (len(applied.Rich) != 0 || len(observed.Rich) != 0) && !mtproto.EqualRichDocuments(applied.Rich, observed.Rich) {
		return TargetChanged
	}
	if applied.Forward != nil {
		if observed.Forward == nil {
			return TargetUnverified
		}
		if *applied.Forward != *observed.Forward {
			return TargetChanged
		}
	}
	if applied.Kind == "text" || applied.Kind == "poll" {
		return ""
	}
	if applied.SupportsCaptionPresentation() && (applied.Spoiler != observed.Spoiler || applied.CaptionAbove != observed.CaptionAbove) {
		return TargetChanged
	}
	if applied.Media.Unique != "" && applied.Media.Unique == observed.Media.Unique {
		return ""
	}
	left, leftOK := targetMediaID(applied.Media)
	right, rightOK := targetMediaID(observed.Media)
	if !leftOK || !rightOK {
		return TargetUnverified
	}
	if left != right {
		return TargetChanged
	}
	return ""
}

func (c Content) SupportsCaptionPresentation() bool {
	return c.Kind == "photo" || c.Kind == "video" || c.Kind == "animation"
}

func targetMediaID(media Media) (int64, bool) {
	if id, err := fileid.DecodeFileID(media.File); err == nil && id.ID != 0 {
		return id.ID, true
	}
	id, err := strconv.ParseInt(media.Unique, 10, 64)
	return id, err == nil && id != 0
}

type targetEntity struct {
	kind, url, language, emoji string
	start, length              int
	user                       int64
}

func targetEntities(entities []models.MessageEntity) []targetEntity {
	out := make([]targetEntity, 0, len(entities))
	for _, e := range entities {
		switch e.Type {
		case "url", "email", "phone_number", "mention", "bot_command", "hashtag", "cashtag":
			// Telegram may infer these annotations from identical plain text.
			continue
		}
		item := targetEntity{kind: string(e.Type), start: e.Offset, length: e.Length, url: e.URL,
			language: e.Language, emoji: e.CustomEmojiID}
		if e.User != nil {
			item.user = e.User.ID
		}
		out = append(out, item)
	}
	slices.SortFunc(out, func(a, b targetEntity) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.length, b.length),
			cmp.Compare(a.kind, b.kind), cmp.Compare(a.url, b.url), cmp.Compare(a.language, b.language),
			cmp.Compare(a.emoji, b.emoji), cmp.Compare(a.user, b.user))
	})
	return out
}
