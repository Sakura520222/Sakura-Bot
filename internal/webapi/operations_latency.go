// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

var httpSurfaces = [...]string{"system", "telegram", "platform", "wiki", "tenant", "other"}
var httpLatencyBounds = [...]time.Duration{
	5 * time.Millisecond, 10 * time.Millisecond, 25 * time.Millisecond,
	50 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond,
	500 * time.Millisecond, time.Second, 2500 * time.Millisecond, 5 * time.Second,
	10 * time.Second, 30 * time.Second,
}

type httpLatencyHistogram struct {
	mu      sync.Mutex
	buckets [len(httpLatencyBounds) + 1]uint64
	sumNano uint64
}

func httpSurface(path string) int {
	switch {
	case path == "/metrics" || path == "/api/health" || strings.HasPrefix(path, "/api/health/"):
		return 0
	case strings.HasPrefix(path, "/webhooks/telegram/"):
		return 1
	case strings.HasPrefix(path, "/api/v1/admin/") || strings.HasPrefix(path, "/api/system/"):
		return 2
	case strings.HasPrefix(path, "/api/public/wiki/") || path == "/wiki" || strings.HasPrefix(path, "/wiki/"):
		return 3
	case strings.HasPrefix(path, "/api/v1/"):
		return 4
	default:
		return 5
	}
}

func (s *operationsStats) observeHTTP(path string, elapsed time.Duration) {
	h := &s.latency[httpSurface(path)]
	index := sort.Search(len(httpLatencyBounds), func(i int) bool {
		return elapsed <= httpLatencyBounds[i]
	})
	h.mu.Lock()
	h.buckets[index]++
	h.sumNano += uint64(elapsed)
	h.mu.Unlock()
}

func (s *operationsStats) writeHTTPLatency(w io.Writer) {
	const metric = "sakura_http_request_duration_seconds"
	fmt.Fprintf(w, "# TYPE %s histogram\n", metric)
	for i, surface := range httpSurfaces {
		h := &s.latency[i]
		h.mu.Lock()
		buckets, sum := h.buckets, h.sumNano
		h.mu.Unlock()
		var count uint64
		for j, bound := range httpLatencyBounds {
			count += buckets[j]
			fmt.Fprintf(w, "%s_bucket{surface=%q,le=\"%g\"} %d\n", metric, surface, bound.Seconds(), count)
		}
		count += buckets[len(httpLatencyBounds)]
		fmt.Fprintf(w, "%s_bucket{surface=%q,le=\"+Inf\"} %d\n", metric, surface, count)
		fmt.Fprintf(w, "%s_sum{surface=%q} %g\n", metric, surface, float64(sum)/float64(time.Second))
		fmt.Fprintf(w, "%s_count{surface=%q} %d\n", metric, surface, count)
	}
}
