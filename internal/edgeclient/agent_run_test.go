// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package edgeclient

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
)

func TestAgentStartupRetriesOnlyTransientFailures(t *testing.T) {
	const device = "00000000000070008000000000000001"
	type failure struct {
		status int
		err    error
	}
	unavailable := failure{status: http.StatusServiceUnavailable}
	connectionRefused := failure{err: &net.OpError{Op: "dial", Err: syscall.Errno(10061)}}
	for _, tc := range []struct {
		name      string
		operation string
		failures  []failure
		timeout   time.Duration
		wantPoll  bool
		wantErr   bool
	}{
		{"continuous run recovers from network and HTTP failures", "run", []failure{connectionRefused, unavailable}, 5 * time.Second, true, false},
		{"shutdown interrupts backoff", "run", []failure{unavailable}, 500 * time.Millisecond, false, false},
		{"once returns temporary failure", "once", []failure{unavailable}, 5 * time.Second, false, true},
		{"manual login returns temporary failure", "login", []failure{unavailable}, 5 * time.Second, false, true},
		{"unknown certificate authority is permanent", "run", []failure{{err: x509.UnknownAuthorityError{}}}, 5 * time.Second, false, true},
		{"unknown hostname is permanent", "run", []failure{{err: &net.DNSError{IsNotFound: true}}}, 5 * time.Second, false, true},
		{"authentication rejection is permanent", "run", []failure{{status: http.StatusUnauthorized}}, 5 * time.Second, false, true},
		{"missing endpoint is permanent", "run", []failure{{status: http.StatusNotFound}}, 5 * time.Second, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
				defer cancel()
				var hellos int
				var polled bool
				httpClient := &http.Client{Transport: historyGuardTransport(func(req *http.Request) (*http.Response, error) {
					if req.Header.Get("X-Sakura-Edge-Signature") == "" {
						t.Error("relay request was not signed")
					}
					status, body := http.StatusOK, ""
					switch path.Base(req.URL.Path) {
					case "hello":
						hellos++
						if hellos <= len(tc.failures) {
							f := tc.failures[hellos-1]
							if f.err != nil {
								return nil, f.err
							}
							status = f.status
						} else {
							body = fmt.Sprintf(`{"code":"OK","data":{"device_id":%q,"state":"active","generation":1,"telegram_id":"42"}}`, device)
						}
					case "poll":
						polled = true
						cancel()
						status = http.StatusServiceUnavailable
					default:
						t.Fatalf("unexpected relay request to %s", req.URL.Path)
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				})}
				wire, err := NewWire("https://relay.example.invalid", device, httpClient)
				if err != nil {
					t.Fatal(err)
				}
				vault := &Vault{Profile: Profile{Key: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Generation: 1, TelegramID: 42, Session: []byte("fixture")}}
				agent := Agent{Wire: wire, Vault: vault}
				if tc.operation == "login" {
					err = agent.Login(ctx, userbotpool.Dialog{})
				} else {
					err = agent.Run(ctx, tc.operation == "once")
				}
				wantHellos := len(tc.failures)
				if tc.wantPoll {
					wantHellos++
				}
				if (err != nil) != tc.wantErr || polled != tc.wantPoll || hellos != wantHellos {
					t.Fatalf("hello calls=%d, polled=%v, err=%v", hellos, polled, err)
				}
			})
		})
	}
}
