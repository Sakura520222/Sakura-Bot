// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package vectors

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	DefaultLegacySnapshotPageSize  = 128
	MaxLegacySnapshotPageSize      = 256
	maxLegacySnapshotKeyBytes      = 4096
	maxLegacySnapshotMetadataBytes = 64 << 10
)

// LegacyVectorIdentity contains lookup hints, not proof of ownership or access.
// SourceID means summary_id or message_id according to the page's table.
// KeySHA256 identifies a bounded raw primary key without exposing an invite URL
// or arbitrary user-provided key. An oversized key is identified by its ordinal
// within this snapshot only.
type LegacyVectorIdentity struct {
	Ordinal        int64
	KeySHA256      string
	ChannelRef     string
	SourceID       int64
	ChunkIndex     int64
	ChunkCount     int64 // Zero when the source does not specify a total.
	Dimension      int64
	EmbeddingBytes int64
	Issues         []string
}

type LegacyVectorPage struct {
	Collection string // TableSummaries or TableMessages
	Rows       []LegacyVectorIdentity
}

type LegacyCollectionManifest struct {
	Version      int64
	VersionKnown bool
	Rows         int64
	FlaggedRows  int64
}

type LegacySnapshotManifest struct {
	SchemaVersion int64
	Summaries     LegacyCollectionManifest
	Messages      LegacyCollectionManifest
}

// ScanLegacySnapshot inventories an existing lite_index.sqlite3 file. One SQLite
// read transaction pins both table versions and both primary-key-ordered cursors.
// Each cursor advances by at most pageSize rows per callback, with no OFFSET
// scan or unbounded primary key copied to Go. Zero selects the default page size.
// The caller may retain a page. On failure, earlier pages are partial observations
// and the returned manifest is empty. No document text or vector is selected.
func ScanLegacySnapshot(ctx context.Context, sqliteFile string, pageSize int, visit func(LegacyVectorPage) error) (LegacySnapshotManifest, error) {
	var empty LegacySnapshotManifest
	if pageSize == 0 {
		pageSize = DefaultLegacySnapshotPageSize
	}
	if pageSize < 1 || pageSize > MaxLegacySnapshotPageSize || visit == nil || strings.TrimSpace(sqliteFile) == "" {
		return empty, errors.New("invalid legacy snapshot arguments")
	}
	db, err := sql.Open("sqlite", buildDSN(sqliteFile))
	if err != nil {
		return empty, legacyReadError(ctx, "open")
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return empty, legacyReadError(ctx, "open")
	}
	defer tx.Rollback()
	versions, err := readSQLiteVersions(ctx, tx)
	if err != nil {
		return empty, legacyReadError(ctx, "schema")
	}
	out := LegacySnapshotManifest{SchemaVersion: requiredVersion,
		Summaries: LegacyCollectionManifest{VersionKnown: versions.sumVer.set, Version: versions.sumVer.val},
		Messages:  LegacyCollectionManifest{VersionKnown: versions.msgVer.set, Version: versions.msgVer.val},
	}
	if err = scanLegacyTable(ctx, tx, TableSummaries, pageSize, &out.Summaries, visit); err != nil {
		return empty, err
	}
	if err = scanLegacyTable(ctx, tx, TableMessages, pageSize, &out.Messages, visit); err != nil {
		return empty, err
	}
	if err = tx.Commit(); err != nil {
		return empty, legacyReadError(ctx, "finish")
	}
	return out, nil
}

func legacyReadError(ctx context.Context, stage string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Driver conversion errors may quote the malformed input value.
	return fmt.Errorf("%w: cannot read legacy vector snapshot (%s)", ErrNotReady, stage)
}

func scanLegacyTable(ctx context.Context, tx *sql.Tx, table string, size int, stats *LegacyCollectionManifest, visit func(LegacyVectorPage) error) error {
	// Evaluate byte caps in SQLite; never send oversized JSON, keys, document
	// bodies, or embeddings to the driver. The tables have WITHOUT ROWID text PKs.
	rows, err := tx.QueryContext(ctx, `SELECT
		CASE WHEN typeof(id)='text' AND octet_length(id)<=? THEN id END,
		CASE WHEN typeof(metadata_json)='text' AND octet_length(metadata_json)<=? THEN metadata_json END,
		CASE WHEN typeof(dim)='integer' THEN dim ELSE 0 END,
		CASE WHEN typeof(embedding)='blob' THEN length(embedding) ELSE -1 END
		FROM `+table+` ORDER BY id`, maxLegacySnapshotKeyBytes, maxLegacySnapshotMetadataBytes)
	if err != nil {
		return legacyReadError(ctx, table)
	}
	defer rows.Close()
	page := make([]LegacyVectorIdentity, 0, size)
	for rows.Next() {
		var key sql.NullString
		var meta []byte
		item := LegacyVectorIdentity{Ordinal: stats.Rows + 1}
		if err := rows.Scan(&key, &meta, &item.Dimension, &item.EmbeddingBytes); err != nil {
			return legacyReadError(ctx, table)
		}
		item.inspect(table, key, meta)
		stats.Rows++
		if len(item.Issues) > 0 {
			stats.FlaggedRows++
		}
		page = append(page, item)
		if len(page) == size {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(LegacyVectorPage{Collection: table, Rows: page}); err != nil {
				return err
			}
			page = make([]LegacyVectorIdentity, 0, size)
		}
	}
	if rows.Err() != nil {
		return legacyReadError(ctx, table)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(page) > 0 {
		return visit(LegacyVectorPage{Collection: table, Rows: page})
	}
	return nil
}

type legacyIdentityMetadata struct {
	Channel json.RawMessage `json:"channel_id"`
	Message json.RawMessage `json:"message_id"`
	Summary json.RawMessage `json:"summary_id"`
	Index   json.RawMessage `json:"chunk_index"`
	Total   json.RawMessage `json:"total_chunks"`
	Count   json.RawMessage `json:"chunk_count"`
}

func (row *LegacyVectorIdentity) inspect(table string, key sql.NullString, metadata []byte) {
	if row.Dimension <= 0 || row.EmbeddingBytes <= 0 || row.EmbeddingBytes%4 != 0 || row.EmbeddingBytes/4 != row.Dimension {
		row.Issues = append(row.Issues, "invalid_vector_shape")
	}
	var keyRef string
	if key.Valid {
		hash := sha256.Sum256([]byte(key.String))
		row.KeySHA256 = hex.EncodeToString(hash[:])
	}
	var validKey bool
	keyRef, row.SourceID, row.ChunkIndex, validKey = legacyPrimaryIdentity(table, key.String)
	if !validKey {
		row.Issues = append(row.Issues, "invalid_or_oversized_key")
	}
	row.ChannelRef = keyRef
	var meta legacyIdentityMetadata
	raw := bytes.TrimSpace(metadata)
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &meta) != nil {
		row.Issues = append(row.Issues, "invalid_or_oversized_metadata")
		return
	}
	ref := legacyChannelRef(legacyScalar(meta.Channel))
	if ref == "" {
		row.Issues = append(row.Issues, "missing_or_invalid_channel")
	} else if keyRef != "" && ref != keyRef {
		row.Issues = append(row.Issues, "channel_mismatch")
	} else {
		row.ChannelRef = ref
	}
	source := meta.Message
	if table == TableSummaries {
		source = meta.Summary
	}
	if len(source) > 0 {
		id, err := strconv.ParseInt(legacyScalar(source), 10, 64)
		if err != nil || id <= 0 || row.SourceID != 0 && row.SourceID != id {
			row.Issues = append(row.Issues, "invalid_or_conflicting_source_id")
		} else {
			row.SourceID = id
		}
	}
	if table == TableMessages {
		if len(meta.Index) > 0 {
			i, err := strconv.ParseInt(legacyScalar(meta.Index), 10, 64)
			if err != nil || i < 0 || validKey && i != row.ChunkIndex {
				row.Issues = append(row.Issues, "invalid_or_conflicting_chunk_index")
			} else {
				row.ChunkIndex = i
			}
		}
		for _, field := range []json.RawMessage{meta.Total, meta.Count} {
			if len(field) == 0 {
				continue
			}
			n, err := strconv.ParseInt(legacyScalar(field), 10, 64)
			if err != nil || n <= row.ChunkIndex || row.ChunkCount != 0 && row.ChunkCount != n {
				row.Issues = append(row.Issues, "invalid_or_conflicting_chunk_count")
				break
			}
			row.ChunkCount = n
		}
	}
}

// Parse integer literals as decimal strings, preserving the low bits of int64
// IDs. Ignore arbitrary objects, arrays, booleans and non-integral numbers.
func legacyScalar(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	s := string(raw)
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return s
	}
	return ""
}

// Only return a numeric peer or a normalized Telegram public alias. Unknown
// references (including invite tokens and URLs with query strings) stay private.
func legacyChannelRef(raw string) string {
	if peer, ok := tenant.ParseTelegramChatID(raw); ok {
		return strconv.FormatInt(peer, 10)
	}
	if alias := tenant.ExtractUsernameAlias(raw); alias != "" {
		return "@" + alias
	}
	return ""
}

func legacyPrimaryIdentity(table, key string) (ref string, id, index int64, ok bool) {
	number := key
	if table == TableMessages {
		separator := strings.LastIndexByte(key, ':')
		if separator < 1 {
			return "", 0, 0, false
		}
		ref = legacyChannelRef(key[:separator])
		if ref == "" {
			return "", 0, 0, false
		}
		number = key[separator+1:]
		if split := strings.IndexByte(number, '#'); split >= 0 {
			suffix := number[split:]
			number = number[:split]
			chunk, isChunk := strings.CutPrefix(suffix, "#chunk_")
			if !isChunk {
				chunk, isChunk = strings.CutPrefix(suffix, "#chunk=")
			}
			n, err := strconv.ParseInt(chunk, 10, 64)
			if !isChunk || err != nil || n < 0 {
				return "", 0, 0, false
			}
			index = n
		}
	}
	id, err := strconv.ParseInt(number, 10, 64)
	if err != nil || id <= 0 {
		return "", 0, 0, false
	}
	return ref, id, index, true
}
