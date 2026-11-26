package handlers

import (
	"context"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/sessions"
	"github.com/go-telegram/bot/models"
)

func TestDurableSubmissionResumesWithMediaReferences(t *testing.T) {
	keys, err := crypto.NewKeyRing("test", map[string][32]byte{"test": {17}})
	if err != nil {
		t.Fatal(err)
	}
	drafts := NewSubmissionDrafts(sessions.NewStore(nil, ""), keys, 81)
	const actor = 313
	first, _, _, _ := newTestHandler(t, nil)
	first.drafts = drafts
	first.download = func(context.Context, TelegramAPI, *models.File) ([]byte, error) {
		t.Fatal("a draft should retain the Telegram file reference")
		return nil, nil
	}
	startToMedia(t, first, actor)
	drive(t, first, photoUpdate(actor))
	if !first.GetUserState(actor) || first.getSession(actor) != nil {
		t.Fatal("draft was only in memory")
	}

	second, _, store, _ := newTestHandler(t, nil)
	second.drafts = drafts
	drive(t, second, textUpdate(actor, "/skip"), textUpdate(actor, "/confirm"))
	if len(store.recs) != 1 || store.recs[0].Draft == nil {
		t.Fatal("confirmed submission has no draft receipt")
	}
	if got := store.recs[0]; got.Title != "T" || got.MediaJSON == nil ||
		!strings.Contains(*got.MediaJSON, `"file_id": "p1"`) || !strings.Contains(*got.MediaJSON, `"file_data": "aGVsbG8="`) {
		t.Fatal("title or attachment lost across the worker replacement")
	}
}
