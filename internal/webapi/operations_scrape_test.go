// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestReadinessUsesConfiguredQdrant(t *testing.T) {
	var response atomic.Int32
	response.Store(200)
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/collections" || r.Header.Get("api-key") != "fixture-qdrant-secret" {
			t.Error("Qdrant readiness did not use the authenticated collection endpoint")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch response.Load() {
		case 200:
			fmt.Fprint(w, `{"status":"ok","result":{"collections":[]}}`)
		case 204:
			fmt.Fprint(w, `{"status":"ok","result":{}}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer probe.Close()
	cfg := newTestConfigWithEnv(t, "QDRANT_URL="+probe.URL+"\nQDRANT_API_KEY=fixture-qdrant-secret\n")
	index, err := newPrivateKnowledge(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := New(Deps{Config: cfg, PrivateKnowledge: index})
	res := webTestResponse(t, server, "GET", "/api/health/ready", "", "", 200)
	if !strings.Contains(res.Body.String(), `"qdrant":"ok"`) {
		t.Fatal(res.Body.String())
	}
	for _, wrong := range []int32{401, 204} {
		response.Store(wrong)
		res := webTestResponse(t, server, "GET", "/api/health/ready", "", "", 503)
		if !strings.Contains(res.Body.String(), `"qdrant":"unreachable"`) ||
			strings.Contains(res.Body.String(), "fixture-qdrant-secret") {
			t.Fatal(res.Body.String())
		}
		webTestResponse(t, server, "GET", "/api/health/live", "", "", 200)
	}
	offline := New(Deps{Config: newTestConfigWithEnv(t, "QDRANT_URL=not-an-endpoint\n")})
	webTestResponse(t, offline, "GET", "/api/health/ready", "", "", 503)
	local := New(Deps{Config: newTestConfigWithEnv(t, "")})
	if res := webTestResponse(t, local, "GET", "/api/health/ready", "", "", 200); strings.Contains(res.Body.String(), "qdrant") {
		t.Fatal(res.Body.String())
	}
}

func TestHTTPMetricsUseBoundedSurfaceHistograms(t *testing.T) {
	var s operationsStats
	s.observeHTTP("/api/v1/admin/communities/private-id", 10*time.Millisecond)
	s.observeHTTP("/api/v1/admin/communities/other-private-id", 35*time.Second)
	s.observeHTTP("/api/public/wiki/secret-topic", time.Second)
	var output bytes.Buffer
	s.writeHTTPLatency(&output)
	requireMetrics(t, output.String(), []string{
		"# TYPE sakura_http_request_duration_seconds histogram",
		`sakura_http_request_duration_seconds_bucket{surface="platform",le="0.005"} 0`,
		`sakura_http_request_duration_seconds_bucket{surface="platform",le="0.01"} 1`,
		`sakura_http_request_duration_seconds_bucket{surface="platform",le="+Inf"} 2`,
		`sakura_http_request_duration_seconds_count{surface="platform"} 2`,
		`sakura_http_request_duration_seconds_sum{surface="platform"} 35.01`,
		`sakura_http_request_duration_seconds_count{surface="wiki"} 1`,
	})
	if strings.Contains(output.String(), "private-id") || strings.Contains(output.String(), "secret-topic") {
		t.Fatal("request path appeared in metrics labels")
	}
}

func requireMetrics(t *testing.T, body string, samples []string) {
	t.Helper()
	for _, sample := range samples {
		if !strings.Contains(body, sample+"\n") {
			t.Errorf("missing metrics sample %q", sample)
		}
	}
}

func TestMetricsRemainAvailableWithoutDatabase(t *testing.T) {
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	// The first query succeeds. A later failure must not export the partially
	// populated schema, queue or billing sample.
	if _, err = raw.Exec("CREATE TABLE schema_migrations(version INTEGER); INSERT INTO schema_migrations VALUES(82)"); err != nil {
		t.Fatal(err)
	}
	s := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_METRICS_TOKEN=metrics-fixture\n"), DB: &db.Manager{DB: raw}})
	webTestResponse(t, s, "GET", "/api/health/live", "", "", 200)
	request := httptest.NewRequest("GET", "/metrics", nil)
	request.Header.Set("Authorization", "Bearer metrics-fixture")
	response := httptest.NewRecorder()
	s.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/plain;") {
		t.Fatalf("metrics not available during SQL failure: %d %s", response.Code, response.Body)
	}
	body := response.Body.String()
	requireMetrics(t, body, []string{
		"sakura_http_requests_total 1",
		"sakura_http_inflight 1",
		`sakura_http_request_duration_seconds_count{surface="system"} 1`,
		"sakura_operations_snapshot_up 0",
	})
	if !strings.Contains(body, "\nsakura_http_duration_seconds_total ") {
		t.Error("missing HTTP duration counter")
	}
	for _, name := range []string{"sakura_schema_version", "sakura_runtime_config_version", "sakura_telegram_backlog",
		"sakura_workflow_backlog_partitions", "sakura_billing_reserved_exposure_micros"} {
		if strings.Contains(body, name) {
			t.Errorf("unavailable SQL metric %s was emitted", name)
		}
	}
}

func TestOperationsMetricCacheBacksOffFailedRefresh(t *testing.T) {
	var cache operationsMetricCache[int]
	var calls atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	refreshDone := make(chan error, 1)
	dbFailure := errors.New("fixture SQL outage")
	load := func(ctx context.Context) (int, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		return 42, dbFailure
	}
	go func() {
		_, err := cache.read(ctx, load)
		refreshDone <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("refresh did not start")
	}
	waitCtx, stopWait := context.WithCancel(ctx)
	waiterDone := make(chan error, 1)
	go func() {
		_, err := cache.read(waitCtx, load)
		waiterDone <- err
	}()
	stopWait()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("canceled caller was blocked behind the refresh")
	}
	close(release)
	if err := <-refreshDone; !errors.Is(err, dbFailure) {
		t.Fatalf("refresh: %v", err)
	}
	if value, err := cache.read(ctx, load); value != 0 || !errors.Is(err, dbFailure) || calls.Load() != 1 {
		t.Fatalf("failed refresh was retried or yielded a partial sample: %d, %v (%d calls)", value, err, calls.Load())
	}
	cache.mu.Lock()
	cache.validUntil = time.Time{}
	cache.mu.Unlock()
	if value, err := cache.read(ctx, func(context.Context) (int, error) { return 7, nil }); err != nil || value != 7 {
		t.Fatalf("sample did not recover when the failure backoff expired: %d, %v", value, err)
	}
}

func TestMySQLOperationsScrapeV60(t *testing.T) {
	source := isolatedMySQLWikiStore(t).DB
	ctx := t.Context()
	migrate := func(version int) {
		t.Helper()
		m, err := database.NewMigrationRunner(tenantstore.P0Migrations()[:version]...)
		if err != nil {
			t.Fatal(err)
		}
		m.LockName = "ops-" + database.NewUUIDv7Hex()
		if _, err := m.Apply(ctx, source); err != nil {
			t.Fatal(err)
		}
	}
	migrate(59)
	mgr := &db.Manager{DB: source}
	p := mgr.PlatformDB()
	tid, cid := tenant.DefaultTenantID, tenant.DefaultCommunityID
	tc := tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	if _, err := billing.NewService(p, database.DialectMySQL).EnsureAccount(tc); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := source.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	exec(`UPDATE billing_accounts SET reserved_exposure_micros=113 WHERE tenant_id=?`, tid)
	asset, err := tenantstore.NewRepository(p).BindManagedChat(tc, cid, -1009694234857, tenant.ChatTypeChannel, "metrics fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO event_partition_locks(tenant_id,community_id,asset_id,head_seq,tail_seq,due_at) VALUES(?,?,?,2,3,0)`, tid, cid, asset.ID)
	wid := database.NewUUIDv7Hex()
	for i, state := range []string{"cancelled", "failed"} {
		run := database.NewUUIDv7Hex()
		exec(`INSERT INTO event_outbox(public_id,tenant_id,community_id,asset_id,workflow_id,version,seq,kind,source_key)
		    VALUES(?,?,?,?,?,1,?,'manual',?)`, run, tid, cid, asset.ID, wid, i+1, "fixture-"+state)
		exec(`INSERT INTO workflow_runs(id,tenant_id,community_id,workflow_id,version,state,created_at,updated_at)
		    VALUES(?,?,?,?,1,?,?,?)`, run, tid, cid, wid, state, now.UnixMilli(), now.UnixMilli())
		exec(`INSERT INTO event_dead_letters(run_id,tenant_id,reason,created_at) VALUES(?,?,'fixture-private-reason',?)`, run, tid, now.UnixMilli())
	}
	for i, row := range []struct{ account, state string }{
		{"main", "pending"}, {"main-native", "working"}, {"assistant", "sending"},
		{"custom-fixture-private-identifier", "working"}, {"custom-fixture-old", "done"},
		{"another-private-identifier", "pending"},
	} {
		exec(`INSERT INTO telegram_webhook_inbox(account_id,bot_id,update_id,tenant_id,kind,payload,partition_key,status,available_at,created_at)
		    VALUES(?,777,?,?,'fixture','fixture-private-body','fixture',?,?,?)`, row.account, i+1, tid, row.state, now.UnixMilli(), now.UnixMilli())
	}
	for i, status := range []string{"dispatching", "done"} {
		exec(`INSERT INTO original_main_updates(bot_id,update_id,chat_id,status,created_ms) VALUES(777,?,1,?,?)`, i+1, status, now.UnixMilli())
	}
	for _, row := range []struct {
		mode, kind, status  string
		age                 time.Duration
		input, output, cost int64
	}{
		{"platform", "provider_reported", "settled", time.Hour, 17, 2, 42},
		{"platform", "estimated_fallback", "settled", time.Hour, 31, 5, 89},
		{"BYOK", "ESTIMATED_FALLBACK", "settled", time.Hour, 3, 1, 0},
		{"fixture-private", "fixture-private-kind", "settled", time.Hour, 1, 1, 0},
		{"platform", "estimated_fallback", "settled", 25 * time.Hour, 90, 9, 620},
		{"platform", "estimated_fallback", "settled", -time.Hour, 100, 100, 700},
		{"platform", "estimated_fallback", "pending", time.Hour, 200, 200, 800},
	} {
		key := database.NewUUIDv7Hex()
		exec(`INSERT INTO ai_usage_records(public_id,tenant_id,idempotency_key,billing_mode,usage_source,input_tokens,
		    output_tokens,total_cost_micros,settlement_status,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			key, tid, key, row.mode, row.kind, row.input, row.output, row.cost, row.status, db.MysqlDatetime6(now.Add(-row.age)))
	}
	migrate(60)
	migrate(60)
	var indexes int
	if err := source.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=DATABASE()
		AND index_name IN ('idx_inbox_ops_backlog','idx_ai_usage_ops_window') AND seq_in_index=1`).Scan(&indexes); err != nil || indexes != 2 {
		t.Fatalf("V60 online indexes missing: %d %v", indexes, err)
	}
	s := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_METRICS_TOKEN=metrics-fixture\n"), DB: mgr})
	scrape := func(ctx context.Context) string {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, "GET", "/metrics", nil)
		req.Header.Set("Authorization", "Bearer metrics-fixture")
		out := httptest.NewRecorder()
		s.ServeHTTP(out, req)
		if out.Code != 200 || out.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("metrics scrape status %d", out.Code)
		}
		body := out.Body.String()
		if strings.Contains(body, "fixture-private") || strings.Contains(body, "metrics-fixture") || strings.Contains(body, tid) {
			t.Fatal("metrics disclosed a credential, identifier or sensitive field")
		}
		return body
	}
	webTestResponse(t, s, "GET", "/api/health/live", "", "", 200)
	requireMetrics(t, scrape(ctx), []string{
		"sakura_operations_snapshot_up 1",
		`sakura_http_request_duration_seconds_count{surface="system"} 1`,
		`sakura_telegram_backlog{account="main",queue="inbox"} 2`,
		`sakura_telegram_backlog{account="assistant",queue="inbox"} 1`,
		`sakura_telegram_backlog{account="custom",queue="inbox"} 1`,
		`sakura_telegram_backlog{account="other",queue="inbox"} 1`,
		`sakura_telegram_backlog{account="main",queue="original"} 1`,
		"sakura_workflow_outbox_backlog 2",
		"sakura_workflow_dead_letters 1",
		"sakura_billing_reserved_exposure_micros 113",
		"sakura_ai_estimated_settlements_24h 2",
		`sakura_ai_settlements_24h{mode="other",usage_source="other"} 1`,
		`sakura_ai_usage_tokens_24h{mode="platform",usage_source="estimated_fallback",direction="input"} 31`,
		`sakura_ai_usage_cost_micros_24h{mode="platform",usage_source="provider_reported"} 42`,
		`sakura_ai_usage_cost_micros_24h{mode="byok",usage_source="estimated_fallback"} 0`,
	})
	exec("UPDATE billing_accounts SET reserved_exposure_micros=250 WHERE tenant_id=?", tid)
	requireMetrics(t, scrape(ctx), []string{"sakura_billing_reserved_exposure_micros 113"})
	s.ops.scrape.mu.Lock()
	s.ops.scrape.validUntil = time.Time{}
	s.ops.scrape.mu.Unlock()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	partial := scrape(canceled)
	requireMetrics(t, partial, []string{"sakura_operations_snapshot_up 0", "sakura_schema_version 60"})
	if strings.Contains(partial, "sakura_billing_reserved_exposure_micros") {
		t.Fatal("scrape returned stale database metrics after sampling failed")
	}
	requireMetrics(t, scrape(ctx), []string{"sakura_billing_reserved_exposure_micros 250"})
}
