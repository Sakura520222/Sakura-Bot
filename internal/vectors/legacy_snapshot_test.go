package vectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLegacySnapshotPagesPinBothCollections(t *testing.T) {
	file := filepath.Join(t.TempDir(), "lite_index.sqlite3")
	writer := openWriter(t, file)
	seedMeta(t, writer, 10, 20)
	appendRow := func(table, key, meta string) {
		t.Helper()
		mustExec(t, writer, "INSERT INTO "+table+" (id,embedding,document,metadata_json,dim,stored_at) VALUES(?,zeroblob(8),'PRIVATE-DOCUMENT',?,2,'fixture')", key, meta)
	}
	appendRow(TableSummaries, "9007199254740993", `{"channel_id":"https://t.me/Sample","summary_id":9007199254740993,"extra":"PRIVATE-METADATA"}`)
	appendRow(TableMessages, "Sample:8#chunk=0", `{"channel_id":"@Sample","message_id":"8","chunk_index":0,"chunk_count":2}`)
	appendRow(TableMessages, "Sample:8#chunk_1", `{"channel_id":"@Sample","message_id":8,"chunk_index":1,"total_chunks":2}`)
	var pages []LegacyVectorPage
	manifest, err := ScanLegacySnapshot(t.Context(), file, 1, func(p LegacyVectorPage) error {
		pages = append(pages, p)
		if len(pages) == 1 {
			// This independent WAL writer changes both versions, adds a summary
			// and removes an unvisited message before the scan opens its second cursor.
			appendRow(TableSummaries, "12", `{"channel_id":17,"summary_id":12}`)
			mustExec(t, writer, "DELETE FROM messages_vectors WHERE id=?", "Sample:8#chunk_1")
			mustExec(t, writer, "UPDATE store_meta SET value=value+1 WHERE key IN ('summaries_version','messages_version')")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if manifest.SchemaVersion != 1 || !manifest.Summaries.VersionKnown || !manifest.Messages.VersionKnown || manifest.Summaries.Version != 10 || manifest.Messages.Version != 20 || manifest.Summaries.Rows != 1 || manifest.Messages.Rows != 2 || manifest.Summaries.FlaggedRows != 0 || manifest.Messages.FlaggedRows != 0 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	if len(pages) != 3 || pages[0].Collection != TableSummaries || pages[1].Collection != TableMessages || pages[2].Collection != TableMessages {
		t.Fatal("wrong page boundaries")
	}
	for _, p := range pages {
		if len(p.Rows) != 1 || p.Rows[0].ChannelRef != "@sample" || p.Rows[0].Dimension != 2 || p.Rows[0].EmbeddingBytes != 8 {
			t.Fatal("unexpected projected identity")
		}
	}
	if pages[0].Rows[0].SourceID != 9007199254740993 || pages[1].Rows[0].SourceID != 8 || pages[2].Rows[0].ChunkIndex != 1 || pages[2].Rows[0].ChunkCount != 2 {
		t.Fatal("lost integer precision or chunk identity")
	}
	digest := sha256.Sum256([]byte("Sample:8#chunk=0"))
	if pages[1].Rows[0].KeySHA256 != hex.EncodeToString(digest[:]) || pages[1].Rows[0].Ordinal != 1 || pages[2].Rows[0].Ordinal != 2 {
		t.Fatal("page rows aliased or reordered")
	}
	b, _ := json.Marshal(pages)
	if strings.Contains(string(b), "PRIVATE-") || strings.Contains(string(b), "Sample:8") {
		t.Fatal("private body, metadata or raw key escaped")
	}
	next, e := ScanLegacySnapshot(t.Context(), file, 0, func(LegacyVectorPage) error { return nil })
	if e != nil || next.Summaries.Rows != 2 || next.Messages.Rows != 1 || next.Summaries.Version != 11 || next.Messages.Version != 21 {
		t.Fatalf("next snapshot: %+v (%v)", next, e)
	}
}

func TestLegacySnapshotQuarantinesUnusableRows(t *testing.T) {
	file := filepath.Join(t.TempDir(), "lite_index.sqlite3")
	db := openWriter(t, file)
	seedMeta(t, db, 1, 1)
	add := func(key, meta string, bytes int) {
		mustExec(t, db, "INSERT INTO messages_vectors(id,embedding,document,metadata_json,dim,stored_at) VALUES(?,zeroblob(?),'SECRET-BODY',?,2,'')", key, bytes, meta)
	}
	add("https://t.me/+SECRET-INVITE:1", `{"channel_id":"https://t.me/+SECRET-INVITE","message_id":"1"}`, 8)
	add("99:2#chunk_3", `{"channel_id":100,"message_id":4,"chunk_index":2,"total_chunks":2}`, 7)
	add("99:3", `{"channel_id":"SECRET-MALFORMED"`, 8)
	add(strings.Repeat("z", maxLegacySnapshotKeyBytes+1), `{"channel_id":"99","message_id":"5","extra":"`+strings.Repeat("S", maxLegacySnapshotMetadataBytes)+`"}`, 8)
	var flags = map[string]bool{}
	pageLengths := []int{}
	manifest, e := ScanLegacySnapshot(t.Context(), file, 3, func(page LegacyVectorPage) error {
		pageLengths = append(pageLengths, len(page.Rows))
		for _, r := range page.Rows {
			for _, issue := range r.Issues {
				flags[issue] = true
			}
		}
		raw, _ := json.Marshal(page)
		if strings.Contains(string(raw), "SECRET") {
			t.Fatal("unsafe reference or text returned")
		}
		return nil
	})
	if e != nil || !slices.Equal(pageLengths, []int{3, 1}) || manifest.Messages.Rows != 4 || manifest.Messages.FlaggedRows != 4 {
		t.Fatalf("invalid rows lost: %+v %v %v", manifest, pageLengths, e)
	}
	for _, issue := range []string{"invalid_or_oversized_key", "invalid_or_oversized_metadata", "missing_or_invalid_channel", "channel_mismatch", "invalid_or_conflicting_source_id", "invalid_or_conflicting_chunk_index", "invalid_or_conflicting_chunk_count", "invalid_vector_shape"} {
		if !flags[issue] {
			t.Errorf("unreported issue %s", issue)
		}
	}
}

func TestLegacySnapshotReadOnlyAndInterrupted(t *testing.T) {
	file := filepath.Join(t.TempDir(), "missing.sqlite3")
	noop := func(LegacyVectorPage) error { return nil }
	if _, err := ScanLegacySnapshot(t.Context(), file, 0, noop); !errors.Is(err, ErrNotReady) {
		t.Fatalf("missing database: %v", err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("audit created a database")
	}
	db := openWriter(t, file)
	seedMeta(t, db, 2, 3)
	mustExec(t, db, "INSERT INTO summaries_vectors(id,embedding,document,metadata_json,dim,stored_at) VALUES('1',zeroblob(4),'','{}',1,'')")
	sentinel := errors.New("stop")
	result, e := ScanLegacySnapshot(t.Context(), file, 1, func(LegacyVectorPage) error { return sentinel })
	if !errors.Is(e, sentinel) || result != (LegacySnapshotManifest{}) {
		t.Fatalf("incomplete manifest: %+v %v", result, e)
	}
	ctx, stop := context.WithCancel(t.Context())
	result, e = ScanLegacySnapshot(ctx, file, 1, func(LegacyVectorPage) error { stop(); return nil })
	if !errors.Is(e, context.Canceled) || result != (LegacySnapshotManifest{}) {
		t.Fatalf("cancelled manifest: %+v %v", result, e)
	}
	if _, e = ScanLegacySnapshot(t.Context(), file, MaxLegacySnapshotPageSize+1, noop); e == nil {
		t.Fatal("unbounded page size")
	}
	mustExec(t, db, "UPDATE store_meta SET value='SECRET-METADATA' WHERE key='schema_version'")
	if _, e = ScanLegacySnapshot(t.Context(), file, 1, noop); !errors.Is(e, ErrNotReady) || strings.Contains(e.Error(), "SECRET") {
		t.Fatal("unsafe driver error")
	}
}
