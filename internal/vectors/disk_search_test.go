// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package vectors

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestDiskSearchMatchesCachedResults(t *testing.T) {
	dir := t.TempDir()
	db := openWriter(t, filepath.Join(dir, dbFileName))
	seedMeta(t, db, 1, 1)
	for _, table := range []string{TableSummaries, TableMessages} {
		insertDoc(t, db, table, "2", basisVec(0), "doc-2",
			map[string]any{"channel_id": -1004, "created_at": "2026-06-01T20:00:00+08:00"})
		insertDoc(t, db, table, "1", basisVec(0), "doc-1",
			map[string]any{"channel_id": "-1004", "created_at": "2026-06-01T12:00:00Z"})
		insertDoc(t, db, table, "3", basisVec(1), "doc-3",
			map[string]any{"channel_id": "-1005"})
		mustExec(t, db, "INSERT INTO "+table+" (id, embedding, document, metadata_json, dim, stored_at) VALUES (?, ?, ?, ?, ?, ?)",
			"4", embedBlob(basisVec(0)), "bad metadata", "{", testDim, "")
		mustExec(t, db, "INSERT INTO "+table+" (id, embedding, document, metadata_json, dim, stored_at) VALUES (?, ?, ?, ?, ?, ?)",
			"0", []byte{0, 1}, "broken vector", "{}", testDim, "")
	}
	cached, disk := New(dir), New(dir)
	disk.cacheBudget = 1
	defer cached.Close()
	defer disk.Close()
	for _, opts := range []Options{
		{Collection: "all", TopK: 3},
		{Collection: "summaries", TopK: 2, ChannelID: "-1004", DateAfter: "2026-06-01T12:00:00", DateBefore: "2026-06-01T12:00:00Z"},
		{Collection: "messages", DateAfter: "bad-date"},
		{Collection: "messages", ChannelID: "unmatched"},
	} {
		want, err := cached.Search(t.Context(), basisVec(0), opts)
		if err != nil {
			t.Fatal(err)
		}
		got, err := disk.Search(t.Context(), basisVec(0), opts)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("search %+v: got %+v (%v), want %+v", opts, got, err, want)
		}
	}
	if _, err := disk.Search(t.Context(), []float32{1}, Options{}); !errors.Is(err, ErrDimensionMismatch) {
		t.Fatalf("dimension check on disk: %v", err)
	}
}

func TestQueuedDiskSearchDoesNotBlockWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := NewReadWrite(t.TempDir(), testDim)
	store.cacheBudget = 1
	defer store.Close()
	if err := store.Insert(ctx, "messages", "a", basisVec(1), "initial", nil); err != nil {
		t.Fatal(err)
	}
	opts := Options{Collection: "messages", TopK: 1}
	if _, err := store.Search(ctx, basisVec(0), opts); err != nil {
		t.Fatal(err)
	}
	reader := store.diskDB
	tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var rows int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages_vectors").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("could not establish a reader snapshot: %d %v", rows, err)
	}
	type searchResult struct {
		hits []Hit
		err  error
	}
	result := make(chan searchResult, 1)
	waitCount := reader.Stats().WaitCount
	go func() {
		hits, err := store.Search(ctx, basisVec(0), opts)
		result <- searchResult{hits, err}
	}()
	for reader.Stats().WaitCount == waitCount {
		if ctx.Err() != nil {
			t.Fatal("second search did not queue behind first reader")
		}
		time.Sleep(time.Millisecond)
	}
	if err := store.Insert(ctx, "messages", "b", basisVec(0), "concurrent write", nil); err != nil {
		t.Fatalf("queued read blocked a write: %v", err)
	}
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages_vectors").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("active reader snapshot changed after write: %d %v", rows, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	got := <-result
	if got.err != nil || len(got.hits) != 1 || got.hits[0].DocID != "b" {
		t.Fatalf("queued query did not see the committed write: %+v", got)
	}
}

func TestCacheBudgetAppliesToWritesAndExternalVersions(t *testing.T) {
	dir := t.TempDir()
	rw, ro := NewReadWrite(dir, testDim), New(dir)
	defer rw.Close()
	defer ro.Close()
	size := estimateCachedRowSize("a", "a", "{}", testDim*4)
	rw.cacheBudget, ro.cacheBudget = size, size
	ctx := t.Context()
	if err := rw.Insert(ctx, "summaries", "a", basisVec(0), "a", nil); err != nil {
		t.Fatal(err)
	}
	if err := rw.Insert(ctx, "messages", "a", basisVec(0), "a", nil); err != nil {
		t.Fatal(err)
	}
	query := func(store *Store, want string, limit int) {
		t.Helper()
		hits, err := store.Search(ctx, basisVec(0), Options{Collection: "messages", TopK: 1})
		if err != nil || len(hits) != limit || limit > 0 && hits[0].DocID != want {
			t.Fatalf("search got %v (%v), expected %q with %d hits", hits, err, want, limit)
		}
	}
	query(rw, "a", 1)
	query(ro, "a", 1)
	oldSummary := (*ro.current.Load()).summaries
	if err := rw.Insert(ctx, "messages", "b", basisVec(0), "b", nil); err != nil {
		t.Fatal(err)
	}
	if entry := (*rw.current.Load()).messages; !entry.diskOnly || len(entry.vecs) != 0 {
		t.Fatal("writer retained a matrix past its cache budget")
	}
	query(ro, "a", 1)
	if snap := *ro.current.Load(); !snap.messages.diskOnly || snap.summaries != oldSummary {
		t.Fatal("reader did not retain just the unaffected cached summaries")
	}
	if _, err := rw.Delete(ctx, "messages", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	query(rw, "b", 1)
	query(ro, "b", 1)
	if _, err := rw.ClearCollection(ctx, "messages"); err != nil {
		t.Fatal(err)
	}
	query(rw, "", 0)
	query(ro, "", 0)
}
