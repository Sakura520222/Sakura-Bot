// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package originalwebhook

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

// HandoverStatus is a read-only projection. Upstream URLs and bot credentials
// stay in the transport layer and are never part of the operator response.
type HandoverStatus struct {
	Supported         bool   `json:"supported"`
	Mode              string `json:"mode"`
	ContinuousSeconds int64  `json:"continuous_seconds"`
	HeartbeatLagMS    *int64 `json:"heartbeat_lag_ms,omitempty"`
	PendingUpdates    *int64 `json:"pending_updates,omitempty"`
	WebhookRegistered *bool  `json:"webhook_registered,omitempty"`
	Ready             bool   `json:"ready"`
	Reason            string `json:"reason"`
}

func QueryReceiver(ctx context.Context, api *tg.DirectBotAPI, token string) (RemoteReceiver, error) {
	var info struct {
		URL     *string `json:"url"`
		Pending *int64  `json:"pending_update_count"`
	}
	if err := api.CallMethodOnce(ctx, token, "getWebhookInfo", nil, &info); err != nil ||
		info.URL == nil || info.Pending == nil || *info.Pending < 0 {
		return RemoteReceiver{}, errors.New("could not verify original main Bot transport with Telegram")
	}
	return RemoteReceiver{URL: *info.URL, Pending: *info.Pending}, nil
}

// ReadHandoverStatus evaluates the same receiver prerequisites as preparation,
// without recording a permit, modifying either receiver, or locking its row.
func (q *Queue) ReadHandoverStatus(ctx context.Context, remote func(context.Context) (RemoteReceiver, error)) (HandoverStatus, error) {
	var o nativeObservation
	err := q.db.QueryRowContext(ctx, `SELECT mode,observed_since_ms,heartbeat_ms
		FROM main_bot_transport WHERE bot_id=?`, q.bot).Scan(&o.mode, &o.since, &o.last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return HandoverStatus{}, err
	}
	state, upstreamErr := remote(ctx)
	return summarizeHandoverStatus(o, state, upstreamErr == nil, time.Now().UnixMilli()), nil
}

func summarizeHandoverStatus(o nativeObservation, state RemoteReceiver, upstreamOK bool, now int64) HandoverStatus {
	status := HandoverStatus{Supported: true, Mode: "unknown"}
	if o.mode == "mtproto" || o.mode == "webhook" {
		status.Mode = o.mode
	}
	if o.last > 0 && o.last <= now {
		lag := now - o.last
		status.HeartbeatLagMS = &lag
		if o.since > 0 && o.since <= o.last {
			status.ContinuousSeconds = (o.last - o.since) / 1000
		}
	}
	if upstreamOK {
		registered := state.URL != ""
		status.PendingUpdates, status.WebhookRegistered = &state.Pending, &registered
	} else {
		state = RemoteReceiver{}
	}
	switch handoverBlockReason(o, state, now) {
	case upstreamWebhookActive:
		status.Reason = "webhook_registered"
	case nativeReceiverInactive:
		status.Reason = "native_inactive"
	case nativeObservationStale:
		status.Reason = "heartbeat_stale"
	case backlogRequiresObservation:
		status.Reason = "backlog_requires_observation"
	case "":
		status.Ready = upstreamOK
		status.Reason = "ready"
		if !upstreamOK {
			status.Reason = "telegram_unavailable"
		}
	}
	return status
}
