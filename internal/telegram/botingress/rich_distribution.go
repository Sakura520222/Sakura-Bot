// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"errors"
	"time"

	"github.com/gotd/td/tgerr"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
)

type nativeRichPublisher interface {
	IsConnected() bool
	SendMessage(context.Context, any, string, mtproto.SendOptions) (int, error)
	EditMessage(context.Context, any, int, string, mtproto.SendOptions) error
}

// UseDistributionRichPublisher attaches the original main Bot's native text
// transport. Collection may run under the UserBot.
func (r *Runtime) UseDistributionRichPublisher(p nativeRichPublisher) {
	r.richPublisher = p
}

func (r *Runtime) publishRichDistribution(ctx context.Context, b distribution.Batch) distribution.Outcome {
	if r.richPublisher == nil {
		return distribution.Outcome{Status: "blocked", Code: "rich_transport_unavailable"}
	}
	if !r.richPublisher.IsConnected() {
		return distribution.Outcome{Status: "pending", Code: "telegram_unavailable", Delay: time.Second}
	}
	m := b.Items[0]
	doc, err := mtproto.DecodeRichDocument(m.Desired.Rich)
	if err != nil {
		return distribution.Outcome{Status: "blocked", Code: "rich_invalid"}
	}
	opts := mtproto.SendOptions{SourceRich: doc, ReplyToMsgID: int(b.ReplyTarget)}
	id, err := r.richPublisher.SendMessage(ctx, b.Rule.TargetChat, "", opts)
	if err != nil {
		out := richDistributionError(err, true, m.Attempts)
		if out.Code == "telegram_rejected" && r.logger != nil {
			r.logger.Warn("频道分发 Rich 消息被 Telegram 拒绝",
				"rule_id", b.Rule.ID, "source_message_id", m.SourceID,
				"target_chat_id", b.Rule.TargetChat, "error", err.Error())
		}
		return out
	}
	if id <= 0 {
		return distribution.Outcome{Status: "unknown", Code: "partial_or_missing_receipt"}
	}
	return distribution.Outcome{Status: "sent", IDs: []int64{int64(id)}, Applied: []distribution.Content{m.Desired}}
}

func (r *Runtime) editRichDistribution(ctx context.Context, target int64, m distribution.Mapping, desired distribution.Content, status string) distribution.Outcome {
	if r.richPublisher == nil {
		return distribution.Outcome{Status: "blocked", Code: "rich_transport_unavailable"}
	}
	if !r.richPublisher.IsConnected() {
		return distribution.Outcome{Status: "pending", Code: "telegram_unavailable", Delay: time.Second}
	}
	doc, err := mtproto.DecodeRichDocument(desired.Rich)
	if err != nil {
		return distribution.Outcome{Status: "blocked", Code: "rich_invalid"}
	}
	err = r.richPublisher.EditMessage(ctx, target, int(m.TargetID), "", mtproto.SendOptions{SourceRich: doc})
	if err != nil && !tgerr.Is(err, "MESSAGE_NOT_MODIFIED") {
		out := richDistributionError(err, false, m.Attempts)
		if out.Code == "telegram_rejected" && r.logger != nil {
			r.logger.Warn("频道分发编辑 Rich 消息被 Telegram 拒绝",
				"source_message_id", m.SourceID, "target_chat_id", target,
				"target_message_id", m.TargetID, "error", err.Error())
		}
		return out
	}
	return distribution.Outcome{Status: status, Applied: []distribution.Content{desired}}
}

func richDistributionError(err error, publish bool, attempts int) distribution.Outcome {
	if wait, ok := tgerr.AsFloodWait(err); ok {
		return distribution.Outcome{Status: "pending", Code: "telegram_429", Delay: max(time.Second, wait), CountFailure: true}
	}
	var rpc *tgerr.Error
	if errors.As(err, &rpc) && rpc.Code >= 400 && rpc.Code < 500 {
		return distribution.Outcome{Status: "blocked", Code: "telegram_rejected"}
	}
	return distError(err, publish, attempts)
}
