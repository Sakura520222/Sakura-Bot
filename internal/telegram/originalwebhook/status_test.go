// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package originalwebhook

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestHandoverStatusFollowsPreparationGate(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UnixMilli()
	fresh := nativeObservation{mode: "mtproto", since: now - time.Hour.Milliseconds(), last: now - 1500}
	covered := fresh
	covered.since = covered.last - telegramRetention.Milliseconds()
	stale := fresh
	stale.last = now - nativeFreshness.Milliseconds() - 1
	for _, tc := range []struct {
		name, reason string
		native       nativeObservation
		remote       RemoteReceiver
		upstream     bool
	}{
		{"zero_backlog", "ready", fresh, RemoteReceiver{}, true},
		{"short_observation", "backlog_requires_observation", fresh, RemoteReceiver{Pending: 9}, true},
		{"covered_backlog", "ready", covered, RemoteReceiver{Pending: 9}, true},
		{"stale_heartbeat", "heartbeat_stale", stale, RemoteReceiver{}, true},
		{"unknown_receiver", "native_inactive", nativeObservation{}, RemoteReceiver{}, true},
		{"unknown_upstream", "telegram_unavailable", fresh, RemoteReceiver{}, false},
		{"registered_webhook", "webhook_registered", fresh, RemoteReceiver{URL: "https://example.invalid/private-receiver"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := summarizeHandoverStatus(tc.native, tc.remote, tc.upstream, now)
			if !status.Supported || status.Ready != (tc.reason == "ready") || status.Reason != tc.reason {
				t.Fatalf("unexpected readiness: %+v", status)
			}
			if tc.upstream && (status.PendingUpdates == nil || *status.PendingUpdates != tc.remote.Pending ||
				status.WebhookRegistered == nil || *status.WebhookRegistered != (tc.remote.URL != "")) {
				t.Fatalf("valid upstream observation was not projected: %+v", status)
			}
			if !tc.upstream && (status.PendingUpdates != nil || status.WebhookRegistered != nil) {
				t.Fatalf("unavailable upstream observation appeared valid: %+v", status)
			}
			body, err := json.Marshal(status)
			if err != nil || strings.Contains(string(body), "private-receiver") {
				t.Fatalf("unsafe transport projection: %q, %v", body, err)
			}
		})
	}
}
