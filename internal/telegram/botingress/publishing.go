// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/publishing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
)

func (r *Runtime) Publications() *publishing.Store { return r.publications }

func publicationOutcome(out distribution.Outcome) publishing.Outcome {
	switch out.Status {
	case "pending":
		return publishing.Outcome{State: publishing.Scheduled, Code: out.Code, RetryAfter: out.Delay}
	case "blocked":
		return publishing.Outcome{State: publishing.Failed, Code: out.Code}
	default:
		return publishing.Outcome{State: publishing.Unknown, Code: "unconfirmed_send"}
	}
}

func (r *Runtime) deliverPublication(ctx context.Context, d publishing.Delivery) publishing.Outcome {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return publishing.Outcome{State: publishing.Failed, Code: "authorization_revoked"}
	}
	wait, err := r.reserveSend(ctx, tc.TenantID, d.ChatID, ratelimit.PriorityBackground, 1)
	if err != nil {
		return publishing.Outcome{State: publishing.Scheduled, Code: "limiter_unavailable", RetryAfter: 5 * time.Second}
	}
	if wait > 0 {
		return publishing.Outcome{State: publishing.Scheduled, Code: "rate_limit", RetryAfter: wait}
	}
	if err := r.CheckDistributionTarget(ctx, d.ChatID); err != nil {
		if errors.Is(err, ErrDistributionRights) {
			return publishing.Outcome{State: publishing.Failed, Code: "telegram_rights"}
		}
		out := distError(err, false, 2)
		if out.Code == "telegram_429" {
			_ = r.floodWait(ctx, d.ChatID, out.Delay)
		}
		return publicationOutcome(out)
	}
	// Recheck the lease, actor and binding after the Telegram permission request.
	chat, err := r.publications.ConfirmDelivery(ctx, d)
	switch {
	case errors.Is(err, publishing.ErrDenied):
		return publishing.Outcome{State: publishing.Failed, Code: "authorization_revoked"}
	case errors.Is(err, publishing.ErrMissing), err == nil && chat != d.ChatID:
		return publishing.Outcome{State: publishing.Failed, Code: "channel_unavailable"}
	case errors.Is(err, publishing.ErrConflict):
		return publishing.Outcome{State: publishing.Unknown, Code: "unconfirmed_send"}
	case err != nil:
		return publishing.Outcome{State: publishing.Scheduled, Code: "authorization_unavailable", RetryAfter: 5 * time.Second}
	}
	var receipt struct {
		ID int64 `json:"message_id"`
	}
	args := map[string]any{
		"chat_id": chat, "text": d.Message.Text, "entities": d.Message.Entities,
		"link_preview_options": map[string]bool{"is_disabled": true},
	}
	if err := r.api.CallMethodOnce(ctx, r.token, "sendMessage", args, &receipt); err != nil {
		out := distError(err, true, 0)
		if out.Code == "telegram_429" {
			_ = r.floodWait(ctx, chat, out.Delay)
		}
		return publicationOutcome(out)
	}
	return publishing.Outcome{State: publishing.Published, MessageID: receipt.ID}
}

func (r *Runtime) RunPublications(ctx context.Context) error {
	if r.publications == nil {
		return nil
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		worked, err := r.publications.Process(ctx, r.deliverPublication)
		delay := time.Second
		if err != nil && ctx.Err() == nil {
			r.logger.Warn("频道定时发布暂时不可用")
		} else if worked {
			delay = 100 * time.Millisecond
		}
		timer.Reset(delay)
	}
}
