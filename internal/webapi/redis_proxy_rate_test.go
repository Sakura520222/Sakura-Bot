// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
)

func TestRedisLoginRateGateIsolatesProxyClientsAcrossReplicas(t *testing.T) {
	uri := os.Getenv("SAKURA_TEST_REDIS_URL")
	if uri == "" {
		t.Skip("SAKURA_TEST_REDIS_URL is not configured")
	}
	settings := "REDIS_URL=" + uri + "\nREDIS_NAMESPACE=webapi-proxy-login-" + database.NewUUIDv7Hex() +
		"\nTRUSTED_PROXIES=127.0.0.1/32\n"
	var servers [2]*Server
	for i := range servers {
		cfg := newTestConfigWithEnv(t, settings)
		store, err := sharedcache.Open(cfg)
		if err != nil || store == nil {
			t.Fatal("open the Redis test fixture", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		servers[i] = New(Deps{Config: cfg, RateGate: store, Logger: webTestLogger()})
		servers[i].authLoginRL = NewIPRateLimiter(2, time.Minute, 4096)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const (
		clientA = "198.51.100.22"
		clientB = "198.51.100.33"
		edge    = "173.245.48.4"
		admit   = http.StatusBadRequest
		limit   = http.StatusTooManyRequests
	)
	for _, tc := range []struct {
		name       string
		replica    int
		xff, cf    []string
		wantStatus int
	}{
		{"client A via trusted proxy", 0, []string{clientA}, []string{"203.0.113.31"}, admit},
		{"same A via Cloudflare on other replica", 1, []string{clientA, edge}, []string{clientA}, admit},
		{"changing untrusted headers cannot reset A", 0, []string{edge, clientA}, []string{"203.0.113.32"}, limit},
		{"client B via same Cloudflare edge", 1, []string{clientB, edge}, []string{clientB}, admit},
		{"forged A header cannot merge B into A", 0, []string{clientB}, []string{clientA}, admit},
		{"B also shares its own limit across replicas", 1, []string{clientB}, nil, limit},
		{"ambiguous header avoids both client buckets", 0, []string{edge}, []string{clientA, clientB}, admit},
		{"reversed ambiguous header uses the same fallback", 1, []string{edge}, []string{clientB, clientA}, admit},
		{"malformed Cloudflare header cannot reset fallback", 0, []string{edge}, []string{"not-an-ip"}, limit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Invalid JSON exercises the admission gate without authenticating an account.
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/auth/login", strings.NewReader("{"))
			r.RemoteAddr = "127.0.0.1:8443"
			r.Header.Set("Content-Type", "application/json")
			for _, value := range tc.xff {
				r.Header.Add("X-Forwarded-For", value)
			}
			for _, value := range tc.cf {
				r.Header.Add("CF-Connecting-IP", value)
			}
			w := httptest.NewRecorder()
			servers[tc.replica].ServeHTTP(w, r)
			if w.Code != tc.wantStatus {
				t.Fatalf("replica %d returned %d, want %d", tc.replica+1, w.Code, tc.wantStatus)
			}
			if tc.wantStatus == limit && w.Header().Get("Retry-After") != "60" {
				t.Fatal("login throttling did not return the retry window")
			}
		})
	}
}
