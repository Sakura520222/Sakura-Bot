// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
)

var telegramAccountClasses = [...]string{"main", "assistant", "custom", "other"}

type opsAIUsage struct {
	mode, source        string
	settlements         int64
	input, output, cost string
}

type operationsScrape struct {
	at             time.Time
	telegram       [len(telegramAccountClasses)]int64
	originalMain   int64
	outbox         string
	deadLetters    int64
	exposureMicros string
	usage          []opsAIUsage
	runtimeTotals  map[string]uint64
	runtimeOK      bool
	userBotsReady  int64
	userBotsOnline int64
}

func (s *Server) sampleOperationsScrape(ctx context.Context) (operationsScrape, error) {
	return s.ops.scrape.read(ctx, s.queryOperationsScrape)
}

func (s *Server) queryOperationsScrape(ctx context.Context) (operationsScrape, error) {
	if s.deps.DB == nil || s.deps.DB.DB == nil {
		return operationsScrape{}, errors.New("missing database")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	platform := s.deps.DB.PlatformDB()
	source := platform.Raw()
	v := operationsScrape{at: time.Now()}
	//nolint:tenantsql // Platform monitoring emits only fixed account classes and counts.
	rows, err := source.QueryContext(ctx, `SELECT CASE
		WHEN account_id IN ('main','main-native') THEN 'main' WHEN account_id='assistant' THEN 'assistant'
		WHEN account_id LIKE 'custom-%' THEN 'custom' ELSE 'other' END AS account_class,COUNT(*)
		FROM telegram_webhook_inbox WHERE status IN ('pending','working','sending') GROUP BY account_class`)
	if err != nil {
		return v, err
	}
	for rows.Next() {
		var account string
		var count int64
		if err := rows.Scan(&account, &count); err != nil {
			rows.Close()
			return v, err
		}
		for i, class := range telegramAccountClasses {
			if class == account {
				v.telegram[i] = count
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return v, err
	}
	rows.Close()
	for _, q := range []struct {
		sql  string
		dest any
	}{
		{`SELECT COUNT(*) FROM original_main_updates WHERE status IN ('pending','dispatching')`, &v.originalMain},
		{`SELECT COALESCE(SUM(tail_seq-head_seq+1),0) FROM event_partition_locks WHERE head_seq<=tail_seq`, &v.outbox},
		{`SELECT COUNT(*) FROM event_dead_letters d JOIN workflow_runs r
			ON r.tenant_id=d.tenant_id AND r.id=d.run_id WHERE r.state='failed'`, &v.deadLetters},
		//nolint:tenantsql // The authenticated platform scrape exports one installation-wide sum.
		{`SELECT COALESCE(SUM(reserved_exposure_micros),0) FROM billing_accounts`, &v.exposureMicros},
	} {
		if err := source.QueryRowContext(ctx, q.sql).Scan(q.dest); err != nil {
			return v, err
		}
	}
	v.usage, err = opsRecentAIUsage(ctx, source, v.at)
	if err != nil {
		return v, err
	}
	v.runtimeTotals, err = opmetrics.Read(ctx, platform)
	if err == nil {
		v.userBotsReady, v.userBotsOnline, err = userbotpool.PlatformOnlineCounts(ctx, platform)
	}
	v.runtimeOK = err == nil
	return v, nil
}

func opsRecentAIUsage(ctx context.Context, source *sql.DB, now time.Time) ([]opsAIUsage, error) {
	now = now.UTC()
	//nolint:tenantsql // AI usage is aggregated into a bounded time window and fixed labels.
	rows, err := source.QueryContext(ctx, `SELECT
		CASE billing_mode WHEN 'platform' THEN 'platform' WHEN 'byok' THEN 'byok' ELSE 'other' END AS mode,
		CASE usage_source WHEN 'provider_reported' THEN 'provider_reported'
			WHEN 'estimated_fallback' THEN 'estimated_fallback' ELSE 'other' END AS source,
		COUNT(*),SUM(input_tokens),SUM(output_tokens),SUM(total_cost_micros)
		FROM ai_usage_records WHERE settlement_status='settled' AND created_at>=? AND created_at<?
		GROUP BY mode,source ORDER BY mode,source`, db.MysqlDatetime6(now.Add(-24*time.Hour)), db.MysqlDatetime6(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var usage []opsAIUsage
	for rows.Next() {
		var u opsAIUsage
		if err := rows.Scan(&u.mode, &u.source, &u.settlements, &u.input, &u.output, &u.cost); err != nil {
			return nil, err
		}
		usage = append(usage, u)
	}
	return usage, rows.Err()
}

func (v operationsScrape) write(w io.Writer) {
	for _, sample := range []struct {
		name  string
		value any
	}{
		{"sakura_operations_snapshot_timestamp_seconds", v.at.Unix()},
		{"sakura_workflow_outbox_backlog", v.outbox},
		{"sakura_workflow_dead_letters", v.deadLetters},
		{"sakura_billing_reserved_exposure_micros", v.exposureMicros},
	} {
		fmt.Fprintf(w, "# TYPE %s gauge\n%s %v\n", sample.name, sample.name, sample.value)
	}
	fmt.Fprintln(w, "# TYPE sakura_telegram_backlog gauge")
	for i, account := range telegramAccountClasses {
		fmt.Fprintf(w, "sakura_telegram_backlog{account=%q,queue=\"inbox\"} %d\n", account, v.telegram[i])
	}
	fmt.Fprintf(w, "sakura_telegram_backlog{account=\"main\",queue=\"original\"} %d\n", v.originalMain)
	fmt.Fprintln(w, "# TYPE sakura_ai_settlements_24h gauge")
	var estimated int64
	for _, u := range v.usage {
		fmt.Fprintf(w, "sakura_ai_settlements_24h{mode=%q,usage_source=%q} %d\n", u.mode, u.source, u.settlements)
		if u.source == "estimated_fallback" {
			estimated += u.settlements
		}
	}
	fmt.Fprintf(w, "# TYPE sakura_ai_estimated_settlements_24h gauge\nsakura_ai_estimated_settlements_24h %d\n", estimated)
	fmt.Fprintln(w, "# TYPE sakura_ai_usage_tokens_24h gauge")
	for _, u := range v.usage {
		fmt.Fprintf(w, "sakura_ai_usage_tokens_24h{mode=%q,usage_source=%q,direction=\"input\"} %s\n", u.mode, u.source, u.input)
		fmt.Fprintf(w, "sakura_ai_usage_tokens_24h{mode=%q,usage_source=%q,direction=\"output\"} %s\n", u.mode, u.source, u.output)
	}
	fmt.Fprintln(w, "# TYPE sakura_ai_usage_cost_micros_24h gauge")
	for _, u := range v.usage {
		fmt.Fprintf(w, "sakura_ai_usage_cost_micros_24h{mode=%q,usage_source=%q} %s\n", u.mode, u.source, u.cost)
	}
	fmt.Fprintln(w, "# TYPE sakura_runtime_observations_up gauge")
	if !v.runtimeOK {
		fmt.Fprintln(w, "sakura_runtime_observations_up 0")
		return
	}
	fmt.Fprintln(w, "sakura_runtime_observations_up 1")
	opmetrics.WritePrometheus(w, v.runtimeTotals)
	fmt.Fprintf(w, "# TYPE sakura_userbot_ready_accounts gauge\nsakura_userbot_ready_accounts %d\n", v.userBotsReady)
	fmt.Fprintf(w, "# TYPE sakura_userbot_online_accounts gauge\nsakura_userbot_online_accounts %d\n", v.userBotsOnline)
	fmt.Fprintf(w, "# TYPE sakura_userbot_online_ratio gauge\nsakura_userbot_online_ratio %g\n", float64(v.userBotsOnline)/float64(max(1, v.userBotsReady)))
}
