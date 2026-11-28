// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package opmetrics collects aggregate runtime observations shared by the service roles.
package opmetrics

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

type Account uint8

const (
	Other Account = iota
	Main
	Assistant
	Custom
	UserBot
)

type Transport uint8

const (
	BotAPI Transport = iota
	MTProto
)

type VectorBackend uint8

const (
	SQLite VectorBackend = iota
	Qdrant
)

var (
	accounts     = [...]string{"other", "main", "assistant", "custom", "userbot"}
	transports   = [...]string{"bot_api", "mtproto"}
	backends     = [...]string{"sqlite", "qdrant"}
	searchBounds = [...]time.Duration{
		5 * time.Millisecond, 10 * time.Millisecond, 25 * time.Millisecond, 50 * time.Millisecond,
		100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second,
		2500 * time.Millisecond, 5 * time.Second, 10 * time.Second, 30 * time.Second,
	}
	active atomic.Pointer[recorder]
)

type histogram struct {
	buckets [len(searchBounds) + 1]uint64
	micros  uint64
}

type samples struct {
	flood  [len(transports)][len(accounts)]uint64
	vector [len(backends)]histogram
}

type recorder struct {
	mu sync.Mutex
	samples
}

// ObserveFloodWait records a response received from Telegram.
func ObserveFloodWait(transport Transport, account Account) {
	r := active.Load()
	if r == nil || int(transport) >= len(transports) || int(account) >= len(accounts) {
		return
	}
	r.mu.Lock()
	r.flood[transport][account]++
	r.mu.Unlock()
}

// ObserveVectorSearch records the duration of a backend search attempt.
func ObserveVectorSearch(backend VectorBackend, elapsed time.Duration) {
	r := active.Load()
	if r == nil || int(backend) >= len(backends) || elapsed < 0 {
		return
	}
	bucket := 0
	for bucket < len(searchBounds) && elapsed > searchBounds[bucket] {
		bucket++
	}
	r.mu.Lock()
	r.vector[backend].buckets[bucket]++
	r.vector[backend].micros += uint64(elapsed.Microseconds())
	r.mu.Unlock()
}

// Start publishes this process's observations to the installation's MySQL database.
// The returned stop function waits for a final flush before the pool closes.
func Start(ctx context.Context, db *database.PlatformDB, log *slog.Logger) func() {
	r := &recorder{}
	if !active.CompareAndSwap(nil, r) {
		return func() {}
	}
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				if ctx.Err() == nil {
					r.flush(ctx, db, log)
				}
			case <-ctx.Done():
				active.CompareAndSwap(r, nil)
				r.flush(context.WithoutCancel(ctx), db, log)
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func floodKey(transport, account string) string { return "flood:" + transport + ":" + account }
func vectorKey(backend string, bucket int) string {
	return "search:" + backend + ":bucket:" + strconv.Itoa(bucket)
}
func vectorTimeKey(backend string) string { return "search:" + backend + ":micros" }

func (r *recorder) flush(ctx context.Context, db *database.PlatformDB, log *slog.Logger) {
	r.mu.Lock()
	collected := r.samples
	r.samples = samples{}
	r.mu.Unlock()

	var tuples []string
	var args []any
	appendCount := func(name string, value uint64) {
		if value > 0 {
			tuples = append(tuples, "(?,?)")
			args = append(args, name, value)
		}
	}
	for i, transport := range transports {
		for j, account := range accounts {
			appendCount(floodKey(transport, account), collected.flood[i][j])
		}
	}
	for i, backend := range backends {
		for j, value := range collected.vector[i].buckets {
			appendCount(vectorKey(backend, j), value)
		}
		appendCount(vectorTimeKey(backend), collected.vector[i].micros)
	}
	if len(args) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// A single statement commits the whole batch. A failed acknowledgement is
	// skipped rather than retried because the database may have applied it.
	_, err := db.Raw().ExecContext(ctx, "INSERT INTO operations_runtime_totals(metric_key, total) VALUES "+
		strings.Join(tuples, ",")+" AS incoming ON DUPLICATE KEY UPDATE total=operations_runtime_totals.total+incoming.total", args...)
	if err != nil {
		log.Warn("运行指标批次未确认")
	}
}

func Read(ctx context.Context, db *database.PlatformDB) (map[string]uint64, error) {
	rows, err := db.Raw().QueryContext(ctx, "SELECT metric_key,total FROM operations_runtime_totals")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	totals := make(map[string]uint64)
	for rows.Next() {
		var key string
		var value uint64
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		totals[key] = value
	}
	return totals, rows.Err()
}

func WritePrometheus(w io.Writer, totals map[string]uint64) {
	fmt.Fprintln(w, "# TYPE sakura_telegram_flood_wait_total counter")
	for _, transport := range transports {
		for _, account := range accounts {
			fmt.Fprintf(w, "sakura_telegram_flood_wait_total{transport=%q,account=%q} %d\n",
				transport, account, totals[floodKey(transport, account)])
		}
	}
	const family = "sakura_vector_search_duration_seconds"
	fmt.Fprintf(w, "# TYPE %s histogram\n", family)
	for _, backend := range backends {
		var count uint64
		for i, bound := range searchBounds {
			count += totals[vectorKey(backend, i)]
			fmt.Fprintf(w, "%s_bucket{backend=%q,le=%q} %d\n", family, backend, strconv.FormatFloat(bound.Seconds(), 'g', -1, 64), count)
		}
		count += totals[vectorKey(backend, len(searchBounds))]
		fmt.Fprintf(w, "%s_bucket{backend=%q,le=\"+Inf\"} %d\n", family, backend, count)
		fmt.Fprintf(w, "%s_sum{backend=%q} %g\n", family, backend, float64(totals[vectorTimeKey(backend)])/1e6)
		fmt.Fprintf(w, "%s_count{backend=%q} %d\n", family, backend, count)
	}
}
