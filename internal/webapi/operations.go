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
	mu       sync.Mutex
	cache    operationsSample
	latency  [len(httpSurfaces)]httpLatencyHistogram
	scrapeMu sync.Mutex
	scrape   operationsScrape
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
	s.ops.mu.Lock()
	defer s.ops.mu.Unlock()
	now := time.Now()
	if s.ops.cache.At > 0 && now.Unix()-s.ops.cache.At < 15 {
		return s.ops.cache, nil
	}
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
	s.ops.cache = v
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
	v, err := s.sampleOperations(r.Context())
	if err != nil {
		w.WriteHeader(503)
		return
	}
	scrape, scrapeErr := s.sampleOperationsScrape(r.Context())
	stats := s.deps.DB.DB.Stats()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	for _, samp := range []struct {
		name, kind string
		value      any
	}{
		{"sakura_http_requests_total", "counter", s.ops.total.Load()}, {"sakura_http_inflight", "gauge", s.ops.active.Load()},
		{"sakura_http_duration_seconds_total", "counter", float64(s.ops.duration.Load()) / 1e9}, {"sakura_db_open_connections", "gauge", stats.OpenConnections},
		{"sakura_db_in_use_connections", "gauge", stats.InUse}, {"sakura_schema_version", "gauge", v.Schema},
		{"sakura_runtime_config_version", "gauge", v.Runtime}, {"sakura_inference_reviews", "gauge", v.Review},
		{"sakura_webhook_backlog", "gauge", v.Deliveries}, {"sakura_workflow_backlog_partitions", "gauge", v.Partitions}, {"sakura_tenant_erasure_jobs", "gauge", v.Offboarding},
	} {
		fmt.Fprintf(w, "# TYPE %s %s\n%s %v\n", samp.name, samp.kind, samp.name, samp.value)
	}
	s.ops.writeHTTPLatency(w)
	fmt.Fprintln(w, "# TYPE sakura_operations_snapshot_up gauge")
	if scrapeErr != nil {
		fmt.Fprintln(w, "sakura_operations_snapshot_up 0")
		return
	}
	fmt.Fprintln(w, "sakura_operations_snapshot_up 1")
	scrape.write(w)
}
