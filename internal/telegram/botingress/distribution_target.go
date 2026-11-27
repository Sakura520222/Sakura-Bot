// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/go-telegram/bot/models"
	"github.com/gotd/td/tgerr"
)

type channelMessageReader interface {
	SelfID() int64
	IsConnected() bool
	FetchChannelMessage(context.Context, int64, string, int64) (*mtproto.IncomingMessage, error)
}

// UseDistributionTargetReader attaches the original Bot session before its
// dispatch worker starts. Standalone Bot API installations handle live edits.
func (r *Runtime) UseDistributionTargetReader(reader channelMessageReader) {
	r.targetReader = reader
}

func (r *Runtime) verifyReviewedNativeSource(ctx context.Context, b distribution.Batch) distribution.Outcome {
	reader := r.targetReader
	unavailable := distribution.Outcome{Status: "pending", Code: "review_source_unavailable", Delay: 30 * time.Second}
	if reader == nil || !reader.IsConnected() || reader.SelfID() != r.botID {
		return unavailable
	}
	for _, m := range b.Items {
		msg, err := reader.FetchChannelMessage(ctx, b.Rule.SourceChat, "", m.SourceID)
		if err != nil {
			if wait, ok := tgerr.AsFloodWait(err); ok {
				unavailable.Code, unavailable.Delay = "telegram_429", max(time.Second, wait)
			}
			return unavailable
		}
		if msg == nil || msg.ChatID != b.Rule.SourceChat {
			return distribution.Outcome{Status: "pending", Code: "review_source_changed", Delay: 30 * time.Second}
		}
		content, ok := distribution.FromMTProto(msg, msg.EditDate != nil)
		if ok && content.Protected {
			return distribution.Outcome{Status: "blocked", Code: "protected_content"}
		}
		if !ok || !m.MatchesReviewedSource(content) {
			return distribution.Outcome{Status: "pending", Code: "review_source_changed", Delay: 30 * time.Second}
		}
	}
	return distribution.Outcome{}
}

func (r *Runtime) targetChannelName(ctx context.Context, id int64) (string, error) {
	chat, err := r.api.GetChat(ctx, r.token, id)
	if err != nil {
		return "", err
	}
	if chat == nil || chat.ID != id || chat.Type != models.ChatTypeChannel {
		return "", ErrDistributionRights
	}
	return chat.Username, nil
}

func (r *Runtime) verifyDistributionTarget(ctx context.Context, rule distribution.Rule, m distribution.Mapping, intended distribution.Content, status string) distribution.Outcome {
	reader := r.targetReader
	unavailable := distribution.Outcome{Status: "pending", Code: "target_unavailable", Delay: time.Second << min(m.Attempts, 7), CountFailure: true}
	if !reader.IsConnected() || reader.SelfID() != r.botID {
		return unavailable
	}
	name, err := r.targetChannelName(ctx, rule.TargetChat)
	if err != nil {
		return distributionRightsOutcome(err, m.Attempts)
	}
	message, err := reader.FetchChannelMessage(ctx, rule.TargetChat, name, m.TargetID)
	if err != nil {
		if wait, ok := tgerr.AsFloodWait(err); ok {
			unavailable.Code, unavailable.Delay = "telegram_429", max(time.Second, wait)
		}
		return unavailable
	}
	if message == nil {
		return distribution.Outcome{Status: "conflict", Code: distribution.TargetRemoved}
	}
	if message.ChatID != rule.TargetChat || int64(message.ID) != m.TargetID {
		return unavailable
	}
	observed, ok := distribution.FromMTProto(message, message.EditDate != nil)
	if rule.ExternalNative() {
		observed, ok = distribution.FromNativeMTProto(message)
	}
	if !ok {
		return distribution.Outcome{Status: "blocked", Code: distribution.TargetUnverified}
	}
	if status != "removed" && distribution.TargetContentConflict(intended, observed) == "" {
		// A previous edit may have succeeded before its receipt was lost.
		return distribution.Outcome{Status: status, Applied: []distribution.Content{intended}}
	}
	switch reason := distribution.TargetContentConflict(m.Applied, observed); reason {
	case distribution.TargetChanged:
		return distribution.Outcome{Status: "conflict", Code: reason}
	case distribution.TargetUnverified:
		return distribution.Outcome{Status: "blocked", Code: reason}
	}
	return distribution.Outcome{}
}
