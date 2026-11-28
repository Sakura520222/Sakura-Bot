package qaruntime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/go-telegram/bot/models"
)

func TestInPlacePollingAcknowledgesAfterRouting(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	one := json.RawMessage(`{"update_id":71,"message":{"message_id":1,"chat":{"id":20,"type":"private"},"text":"legacy"}}`)
	two := json.RawMessage(`{"update_id":72,"message":{"message_id":2,"chat":{"id":-100222,"type":"supergroup"},"text":"tenant"}}`)
	var offsets, legacy []int64
	attempts := 0
	fetch := func(_ context.Context, offset int64) ([]json.RawMessage, error) {
		offsets = append(offsets, offset)
		switch len(offsets) {
		case 1:
			return []json.RawMessage{one, two}, nil
		case 2:
			return []json.RawMessage{two}, nil
		default:
			cancel()
			return nil, context.Canceled
		}
	}
	pollQA(ctx, fetch, func(_ context.Context, raw json.RawMessage) (bool, error) {
		if string(raw) == string(one) {
			return false, nil
		}
		attempts++
		if attempts == 1 {
			return true, errors.New("storage offline")
		}
		return true, nil
	}, func(_ context.Context, u *models.Update) { legacy = append(legacy, u.ID) }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if !slices.Equal(offsets, []int64{0, 72, 73}) || !slices.Equal(legacy, []int64{71}) || attempts != 2 {
		t.Fatalf("offsets=%v legacy=%v hosted attempts=%d", offsets, legacy, attempts)
	}
}
