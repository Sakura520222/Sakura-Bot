// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package vectors

import (
	"container/heap"
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"time"
)

func (s *Store) diskReaderLocked() (*sql.DB, error) {
	if s.db == nil {
		return nil, ErrNotReady
	}
	if s.diskDB == nil {
		db, err := sql.Open("sqlite", buildDSN(s.dbFile))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrNotReady, err)
		}
		// Queue cold scans with context cancellation. An active scan owns
		// its WAL snapshot without occupying the writer or the store lock.
		db.SetMaxOpenConns(1)
		s.diskDB = db
	}
	return s.diskDB, nil
}

func (s *Store) searchDisk(ctx context.Context, reader *sql.DB, collection string, q []float32, topK int, channel string, after, before *time.Time) ([]Hit, error) {
	tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotReady, err)
	}
	defer tx.Rollback()

	var summaries, messages []Hit
	if collection != "messages" {
		summaries, err = searchDiskCollection(ctx, tx, TableSummaries, q, s.expectedDim, topK, channel, after, before)
		if err != nil {
			return nil, err
		}
	}
	if collection != "summaries" {
		messages, err = searchDiskCollection(ctx, tx, TableMessages, q, s.expectedDim, topK, channel, after, before)
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	switch collection {
	case "summaries":
		return summaries, nil
	case "messages":
		return messages, nil
	default:
		return mergeHits(summaries, messages, topK), nil
	}
}

type diskScore struct {
	id         string
	similarity float64
}

func betterDiskScore(a, b diskScore) bool {
	if math.IsNaN(a.similarity) {
		return math.IsNaN(b.similarity) && a.id < b.id
	}
	if math.IsNaN(b.similarity) {
		return true
	}
	if a.similarity == b.similarity {
		return a.id < b.id
	}
	return a.similarity > b.similarity
}

// diskScores is a min-heap with the least relevant candidate at its root.
type diskScores []diskScore

func (h diskScores) Len() int           { return len(h) }
func (h diskScores) Less(i, j int) bool { return betterDiskScore(h[j], h[i]) }
func (h diskScores) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *diskScores) Push(value any)    { *h = append(*h, value.(diskScore)) }
func (h *diskScores) Pop() any {
	old := *h
	index := len(old) - 1
	value := old[index]
	old[index] = diskScore{}
	*h = old[:index]
	return value
}

func searchDiskCollection(ctx context.Context, tx *sql.Tx, table string, q []float32, expectedDim, topK int, channel string, after, before *time.Time) ([]Hit, error) {
	scores, err := scoreDiskRows(ctx, tx, table, q, expectedDim, topK, channel, after, before)
	if err != nil || scores == nil {
		return nil, err
	}
	sort.Slice(scores, func(i, j int) bool { return betterDiskScore(scores[i], scores[j]) })

	// Hydrate only the top-K documents from the same SQLite snapshot used
	// for scoring. Other rows never allocate or retain document strings.
	hits := make([]Hit, 0, len(scores))
	for start := 0; start < len(scores); start += deleteChunkSize {
		batch := scores[start:min(start+deleteChunkSize, len(scores))]
		ids := make([]string, len(batch))
		for i, score := range batch {
			ids[i] = score.id
		}
		docs, err := queryStoredRows(ctx, tx, table, GetFilter{IDs: ids, IncludeDocs: true, IncludeMeta: true})
		if err != nil {
			return nil, err
		}
		byID := make(map[string]StoredRow, len(docs))
		for _, row := range docs {
			byID[row.ID] = row
		}
		for _, score := range batch {
			row := byID[score.id]
			hits = append(hits, Hit{DocID: row.ID, Document: row.Document, Metadata: row.Metadata, Similarity: score.similarity})
		}
	}
	return hits, nil
}

func scoreDiskRows(ctx context.Context, tx *sql.Tx, table string, q []float32, expectedDim, topK int, channel string, after, before *time.Time) (diskScores, error) {
	filtered := channel != "" || after != nil || before != nil
	fields := "id, dim, embedding"
	var id, metadata string
	var dim int
	var embedding sql.RawBytes
	destinations := []any{&id, &dim, &embedding}
	if filtered {
		fields += ", metadata_json"
		destinations = append(destinations, &metadata)
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+fields+" FROM "+table+" ORDER BY id")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotReady, err)
	}
	defer rows.Close()

	var scores diskScores
	vec := make([]float32, len(q))
	for rows.Next() {
		if err := rows.Scan(destinations...); err != nil {
			return nil, err
		}
		if dim <= 0 || len(embedding)%4 != 0 || dim != len(embedding)/4 {
			continue
		}
		if expectedDim == 0 {
			expectedDim = dim
		}
		if dim != expectedDim {
			continue
		}
		if dim != len(q) {
			return nil, ErrDimensionMismatch
		}
		if scores == nil {
			scores = diskScores{}
		}
		if filtered && !matchesDiskMetadata(metadata, channel, after, before) {
			continue
		}
		for i := range vec {
			vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(embedding[i*4:]))
		}
		normalizeInPlace(vec)
		score := diskScore{id: id, similarity: dot(vec, q)}
		if len(scores) < topK {
			heap.Push(&scores, score)
		} else if betterDiskScore(score, scores[0]) {
			scores[0] = score
			heap.Fix(&scores, 0)
		}
	}
	return scores, rows.Err()
}

func matchesDiskMetadata(raw, channel string, after, before *time.Time) bool {
	meta, _ := decodeMetadata(raw)
	if channel != "" && canonChannelID(meta["channel_id"]) != channel {
		return false
	}
	if after == nil && before == nil {
		return true
	}
	created, ok := parseISODateTime(metadataString(meta, "created_at"))
	return ok && (after == nil || !created.Before(*after)) && (before == nil || !created.After(*before))
}
