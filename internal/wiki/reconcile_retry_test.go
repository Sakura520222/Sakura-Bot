// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package wiki

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type reconcileInvoker func(context.Context, bin.Encoder, bin.Decoder) error

func (f reconcileInvoker) Invoke(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
	return f(ctx, in, out)
}

func TestWikiReconcileResumesAfterTelegramFloodWait(t *testing.T) {
	ctx := t.Context()
	store := isolatedWikiStore(t)
	if err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	const channelID = 900013
	channel, err := store.RegisterChannel(ctx, ChannelEntity{ID: channelID, Title: "History", Broadcast: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	channel.Config.Enabled = true
	if err := store.ConfigureChannel(ctx, channel.ID, channel.Config, "integration"); err != nil {
		t.Fatal(err)
	}
	created := time.Unix(1700000000, 0).UTC()
	const checkpoint = 10
	const lastID = checkpoint + 101
	for mid := int64(checkpoint + 1); mid <= lastID; mid++ {
		if _, err := store.PutSource(ctx, PutSourceInput{
			ChannelID: channel.ID, SourceType: "message", ExternalID: strconv.FormatInt(mid, 10),
			MessageID: &mid, Body: "fixture", Category: "text", CreatedAt: created,
		}); err != nil {
			t.Fatal(err)
		}
	}
	id, err := store.EnqueueJob(ctx, nil, channel.ID, "reconcile", "integration", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, "UPDATE wiki_jobs SET attempts=? WHERE id=?", channel.Config.Retries, id); err != nil {
		t.Fatal(err)
	}
	job, err := store.ClaimJob(ctx)
	if err != nil || job == nil || job.ID != id {
		t.Fatalf("claim initial job: %v %v", job, err)
	}
	job.Cursor["reconcile_id"] = checkpoint
	job.Progress["stage"] = "reconcile"
	job.Progress["reconciled"] = checkpoint

	peer := &tg.Channel{ID: channelID, Broadcast: true, Title: "History", Photo: &tg.ChatPhotoEmpty{}}
	peer.SetAccessHash(1234)
	calls := 0
	const floodSeconds = 73
	client := mtproto.NewClientFromInvoker(reconcileInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		request, ok := in.(*tg.ChannelsGetMessagesRequest)
		if !ok {
			return fmt.Errorf("unexpected Telegram request %T", in)
		}
		calls++
		firstID, count := checkpoint+1, 100
		if calls > 1 {
			firstID, count = lastID, 1
		}
		if len(request.ID) != count {
			t.Fatalf("call %d requested %d IDs, want %d", calls, len(request.ID), count)
		}
		messages := make([]tg.MessageClass, 0, count)
		for i, input := range request.ID {
			mid := input.(*tg.InputMessageID).ID
			if mid != firstID+i {
				t.Fatalf("call %d requested ID %d, want %d", calls, mid, firstID+i)
			}
			messages = append(messages, &tg.Message{
				ID: mid, PeerID: &tg.PeerChannel{ChannelID: channelID}, Date: int(created.Unix()), Message: "fixture",
			})
		}
		if calls == 2 {
			return tgerr.New(420, "FLOOD_WAIT_73")
		}
		var reply bin.Buffer
		if err := (&tg.MessagesChannelMessages{Count: count, Messages: messages, Chats: []tg.ChatClass{peer}}).Encode(&reply); err != nil {
			return err
		}
		return out.Decode(&reply)
	}), mtproto.WithSelf(50, "fixture"))
	client.Peers().ApplyUsersChats(nil, []tg.ChatClass{peer})
	client.SetConnected(true)
	runtime := &Runtime{Store: store, Collector: NewCollector(store, func() mtproto.Messenger { return client }), logger: slog.Default()}
	err = runtime.collectJob(ctx, job, channel)
	var limited *mtproto.FloodWaitError
	if !errors.As(err, &limited) || limited.Seconds != floodSeconds || calls != 2 {
		t.Fatalf("expected Telegram to require a %d-second wait after one batch, got %v after %d calls", floodSeconds, err, calls)
	}
	if err := runtime.handleJobError(ctx, job, err); err != nil {
		t.Fatal(err)
	}
	var status string
	var attempts, delay int
	if err := store.DB.QueryRowContext(ctx, `SELECT status,attempts,TIMESTAMPDIFF(SECOND,updated_at,next_attempt) FROM wiki_jobs WHERE id=?`, id).
		Scan(&status, &attempts, &delay); err != nil {
		t.Fatal(err)
	}
	if status != "partial" || attempts != channel.Config.Retries || delay != floodSeconds {
		t.Fatalf("status=%s attempts=%d wait=%d", status, attempts, delay)
	}
	if next, err := store.ClaimJob(ctx); err != nil || next != nil {
		t.Fatalf("job was claimable during the Telegram wait: %v %v", next, err)
	}
	if _, err := store.DB.ExecContext(ctx, "UPDATE wiki_jobs SET next_attempt=UTC_TIMESTAMP(6) WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	job, err = store.ClaimJob(ctx)
	if err != nil || job == nil || job.ID != id {
		t.Fatalf("claim continued job: %v %v", job, err)
	}
	if mapInt(job.Cursor, "reconcile_id") != lastID-1 || mapInt(job.Progress, "reconciled") != lastID-1 {
		t.Fatalf("checkpoint not retained: %v %v", job.Cursor, job.Progress)
	}
	if err := runtime.collectJob(ctx, job, channel); err != nil {
		t.Fatal(err)
	}
	if calls != 3 || mapInt(job.Cursor, "reconcile_id") != lastID || mapInt(job.Progress, "reconciled") != lastID ||
		mapInt(job.Progress, "reconcile_total") != lastID || mapString(job.Progress, "error_detail") != "" {
		t.Fatalf("unexpected continuation after %d calls: %v %v", calls, job.Cursor, job.Progress)
	}
}
