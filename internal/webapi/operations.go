// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/version"
)

type operationsStats struct {
	total    atomic.Uint64
	active   atomic.Int64
	duration atomic.Uint64
	base     operationsMetricCache[operationsSample]
	latency  [len(httpSurfaces)]httpLatencyHistogram
	scrape   operationsMetricCache[operationsScrape]
}

type operationsMetricCache[T any] struct {
	mu         sync.Mutex
	value      T
	err        error
	validUntil time.Time
	refreshing chan struct{}
}

// Allow one refresh to query SQL without holding the state mutex. Other
// callers can still cancel, and failures briefly suppress repeated queries.
func (c *operationsMetricCache[T]) read(ctx context.Context, load func(context.Context) (T, error)) (T, error) {
	var zero T
	for {
		c.mu.Lock()
		started := time.Now()
		if started.Before(c.validUntil) {
			v, err := c.value, c.err
			c.mu.Unlock()
			return v, err
		}
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return zero, err
		}
		if refreshing := c.refreshing; refreshing != nil {
			c.mu.Unlock()
			select {
			case <-refreshing:
				continue
			case <-ctx.Done():
				return zero, ctx.Err()
			}
		}
		refreshing := make(chan struct{})
		c.refreshing = refreshing
		c.mu.Unlock()

		v, err := load(ctx)
		expires := started.Add(15 * time.Second)
		if err != nil {
			v = zero
			expires = time.Now().Add(2 * time.Second)
		}
		c.mu.Lock()
		// An individual scrape ending early says nothing about SQL health.
		if ctx.Err() == nil {
			c.value, c.err, c.validUntil = v, err, expires
		}
		c.refreshing = nil
		close(refreshing)
		c.mu.Unlock()
		return v, err
	}
}

type operationsSample struct {
	At          int64 `json:"sampled_at"`
	Schema      int64 `json:"schema_version"`
	Runtime     int64 `json:"runtime_config_version"`
	Review      int64 `json:"inference_reviews"`
	Deliveries  int64 `json:"webhook_backlog"`
	Partitions  int64 `json:"workflow_backlog_partitions"`
	Offboarding int64 `json:"tenant_erasure_jobs"`
}

func (s *Server) sampleOperations(ctx context.Context) (operationsSample, error) {
	return s.ops.base.read(ctx, s.queryOperations)
}

func (s *Server) queryOperations(ctx context.Context) (operationsSample, error) {
	now := time.Now()
	var v operationsSample
	if s.deps.DB == nil || s.deps.DB.DB == nil {
		return v, errors.New("missing database")
	}
	db := s.deps.DB.DB
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// These platform aggregates deliberately expose only counts, without identifiers or private records.
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&v.Schema); err != nil {
		return v, err
	}
	if err := db.QueryRowContext(ctx, `SELECT version FROM tenant_configs WHERE tenant_id=? AND namespace='runtime_config_v1'`, tenant.DefaultTenantID).Scan(&v.Runtime); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	for _, m := range []struct {
		query string
		value *int64
	}{
		//nolint:tenantsql // Platform health exposes a single count of pending financial reviews, without tenant records.
		{`SELECT COUNT(*) FROM billing_inference_calls WHERE state='review'`, &v.Review},
		{`SELECT COUNT(*) FROM webhook_deliveries WHERE state IN ('pending','sending')`, &v.Deliveries},
		{`SELECT COUNT(*) FROM event_partition_locks WHERE head_seq<=tail_seq`, &v.Partitions},
		{`SELECT COUNT(*) FROM tenant_erasure_jobs`, &v.Offboarding},
	} {
		if err := db.QueryRowContext(ctx, m.query).Scan(m.value); err != nil {
			return v, err
		}
	}
	v.At = now.Unix()
	return v, nil
}
func (s *Server) handleOperations(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermPlatformOps, rbac.Resource{}); err != nil {
		writeV1Error(w, 403, "PLATFORM_OPS_REQUIRED", "需要平台运维权限", nil)
		return
	}
	snap, err := s.sampleOperations(r.Context())
	if err != nil {
		writeV1Error(w, 503, "OPERATIONS_UNAVAILABLE", "暂时无法采集平台指标", nil)
		return
	}
	stats := s.deps.DB.DB.Stats()
	writeV1OK(w, 200, map[string]any{"queues": snap, "version": version.Version, "revision": version.BuildRevision(), "deploy_mode": s.deployMode(), "uptime_seconds": int64(time.Since(s.startedAt).Seconds()),
		"active_requests": s.ops.active.Load(), "requests": s.ops.total.Load(), "db_open": stats.OpenConnections, "db_in_use": stats.InUse, "db_limit": stats.MaxOpenConnections, "redis_configured": s.deps.Cache != nil}, "")
}
func (s *Server) prometheus(w http.ResponseWriter, r *http.Request) {
	if s.deps.Config == nil || s.deps.Config.Env == nil {
		http.NotFound(w, r)
		return
	}
	token := s.deps.Config.Env.Get("SAKURA_METRICS_TOKEN")
	if token == "" {
		http.NotFound(w, r)
		return
	}
	scheme, raw, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	a, b := sha256.Sum256([]byte(raw)), sha256.Sum256([]byte(token))
	w.Header().Set("Cache-Control", "no-store")
	if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(a[:], b[:]) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.WriteHeader(401)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	writeMetrics := func(samples []operationsMetric) {
		for _, samp := range samples {
			fmt.Fprintf(w, "# TYPE %s %s\n%s %v\n", samp.name, samp.kind, samp.name, samp.value)
		}
	}
	writeMetrics([]operationsMetric{
		{"sakura_http_requests_total", "counter", s.ops.total.Load()}, {"sakura_http_inflight", "gauge", s.ops.active.Load()},
		{"sakura_http_duration_seconds_total", "counter", float64(s.ops.duration.Load()) / 1e9},
	})
	s.ops.writeHTTPLatency(w)
	v, err := s.sampleOperations(r.Context())
	if err != nil {
		writeMetrics([]operationsMetric{{"sakura_operations_snapshot_up", "gauge", 0}})
		return
	}
	stats := s.deps.DB.DB.Stats()
	writeMetrics([]operationsMetric{
		{"sakura_db_open_connections", "gauge", stats.OpenConnections},
		{"sakura_db_in_use_connections", "gauge", stats.InUse}, {"sakura_schema_version", "gauge", v.Schema},
		{"sakura_runtime_config_version", "gauge", v.Runtime}, {"sakura_inference_reviews", "gauge", v.Review},
		{"sakura_webhook_backlog", "gauge", v.Deliveries}, {"sakura_workflow_backlog_partitions", "gauge", v.Partitions}, {"sakura_tenant_erasure_jobs", "gauge", v.Offboarding},
	})
	scrape, scrapeErr := s.sampleOperationsScrape(r.Context())
	if scrapeErr != nil {
		writeMetrics([]operationsMetric{{"sakura_operations_snapshot_up", "gauge", 0}})
		return
	}
	writeMetrics([]operationsMetric{{"sakura_operations_snapshot_up", "gauge", 1}})
	scrape.write(w)
}

type operationsMetric struct {
	name, kind string
	value      any
}
