// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package edgeclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
)

type historyGuardTransport func(*http.Request) (*http.Response, error)

func (f historyGuardTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type guardedHistoryReader struct {
	userbotpool.Transport
	reads int
}

func (r *guardedHistoryReader) Read(ctx context.Context, a userbotpool.Access, _ tenant.ManagedChat, _ userbotpool.Peer, _ userbotpool.Job) (userbotpool.Page, []byte, error) {
	r.reads++
	if err := a.Guard(ctx); err != nil {
		// A cancelled source read may return only context.Canceled, not the
		// actual relay failure that stopped it.
		return userbotpool.Page{}, nil, context.Canceled
	}
	return userbotpool.Page{}, nil, errors.New("fixture Telegram read failure")
}

func TestHistoryGuardFailureDoesNotReportSourceFailure(t *testing.T) {
	const device = "00000000000070008000000000000001"
	const chat = -1001234567890
	for _, tc := range []struct {
		name             string
		lostGuard, reads int
		wantReport       bool
	}{
		{"guard loss before read", 1, 0, false},
		{"guard loss during read", 2, 1, false},
		{"genuine Telegram failure", 0, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var guards atomic.Int32
			var reported atomic.Bool
			client := &http.Client{Transport: historyGuardTransport(func(req *http.Request) (*http.Response, error) {
				var data any
				switch path.Base(req.URL.Path) {
				case "poll":
					data = map[string]any{"work": edgerelay.Work{ID: device, Fence: device, Community: device, Asset: device, Chat: chat,
						Since: time.Now().Add(-time.Hour).Unix(), Limit: 1}}
				case "guard":
					if guards.Add(1) == int32(tc.lostGuard) {
						return nil, errors.New("fixture relay connection lost")
					}
					data = map[string]int64{"lease_until": time.Now().Add(time.Minute).UnixMilli()}
				case "fail":
					reported.Store(true)
					var payload struct{ Reason string }
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || payload.Reason != "unavailable" {
						t.Errorf("incorrect data failure report: %+v, %v", payload, err)
					}
				default:
					t.Errorf("unexpected request to %s", req.URL.Path)
				}
				body, err := json.Marshal(map[string]any{"code": "OK", "data": data})
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
			})}
			wire, err := NewWire("https://relay.example.invalid", device, client)
			if err != nil {
				t.Fatal(err)
			}
			reader := &guardedHistoryReader{}
			vault := &Vault{Profile: Profile{Key: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Generation: 1,
				Session: []byte("fixture"), Allowed: map[int64]Access{chat: {MaxDays: 1}}}}
			worked, err := (Agent{Wire: wire, Vault: vault, Telegram: reader}).Step(t.Context(), device)
			if !worked || reader.reads != tc.reads || reported.Load() != tc.wantReport || (err == nil) != tc.wantReport || errors.Is(err, context.Canceled) {
				t.Fatalf("read=%d work=%v report=%v err=%v", reader.reads, worked, reported.Load(), err)
			}
		})
	}
}
