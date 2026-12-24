// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package wiki

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestWikiRevisionVisibilityIndexMigration(t *testing.T) {
	store := isolatedWikiStore(t)
	ctx := t.Context()

	// 1. 新库初始化：表内建好覆盖索引。
	if err := store.Initialize(ctx); err != nil {
		t.Fatalf("fresh Initialize failed: %v", err)
	}
	assertRevisionVisibilityIndex(t, store.DB)

	// 2. 重复初始化幂等。
	if err := store.Initialize(ctx); err != nil {
		t.Fatalf("repeated Initialize failed: %v", err)
	}
	assertRevisionVisibilityIndex(t, store.DB)

	// 3. 模拟已有 v1 老库（缺少 wiki_revision_visibility 索引，但已有历史修订行），升级时在线补齐。
	ch, err := store.RegisterChannel(ctx, ChannelEntity{ID: 910001, Title: "Migration", Username: "wiki_mig", Broadcast: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	pageID := NewID()
	revID := NewID()
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_pages (id, channel_id, entity_key, title, slug, kind, topic, updated_at)
		VALUES (?, ?, ?, '迁移词条', ?, 'Topic', '测试', UTC_TIMESTAMP(6))
	`, pageID, ch.ID, Digest("mig"), pageID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_page_revisions
		(id, channel_id, page_id, document, content_hash, search_text, approved, rejected, created_at)
		VALUES (?, ?, ?, '{"title":"迁移词条"}', ?, '迁移词条', TRUE, FALSE, UTC_TIMESTAMP(6))
	`, revID, ch.ID, pageID, Digest("doc")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, "ALTER TABLE wiki_page_revisions DROP INDEX wiki_revision_visibility"); err != nil {
		t.Fatalf("drop index for legacy simulation failed: %v", err)
	}
	if err := store.Initialize(ctx); err != nil {
		t.Fatalf("legacy upgrade Initialize failed: %v", err)
	}
	assertRevisionVisibilityIndex(t, store.DB)

	var keptID string
	if err := store.DB.QueryRowContext(ctx, "SELECT id FROM wiki_page_revisions WHERE id=?", revID).Scan(&keptID); err != nil || keptID != revID {
		t.Fatalf("existing revision row damaged after migration: id=%q err=%v", keptID, err)
	}
}

func assertRevisionVisibilityIndex(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `
		SELECT COLUMN_NAME
		FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA = DATABASE()
		  AND TABLE_NAME = 'wiki_page_revisions'
		  AND INDEX_NAME = 'wiki_revision_visibility'
		ORDER BY SEQ_IN_INDEX
	`)
	if err != nil {
		t.Fatalf("query information_schema.STATISTICS failed: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var cols []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, col)
	}
	want := []string{"id", "channel_id", "approved", "rejected"}
	if !reflect.DeepEqual(cols, want) {
		t.Fatalf("wiki_revision_visibility columns = %v, want %v", cols, want)
	}
}

func TestPublicChannelsMySQLSnapshotBypass(t *testing.T) {
	store := isolatedWikiStore(t)
	ctx := t.Context()
	if err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	ch, err := store.RegisterChannel(ctx, ChannelEntity{ID: 910002, Title: "Snap", Username: "wiki_snap", Broadcast: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultWikiConfig()
	cfg.Enabled = true
	cfg.Public = true
	if err := store.ConfigureChannel(ctx, ch.ID, cfg, "test"); err != nil {
		t.Fatal(err)
	}
	seedPublishedWikiPage(t, store, ch.ID, "测试主题", "text", 101)

	reader := NewPublicReader(store)
	// 先预热缓存。
	warm, err := reader.Channels(ctx)
	if err != nil || len(warm) != 1 || warm[0]["page_count"] != 1 {
		t.Fatalf("warm Channels() = %#v (%v)", warm, err)
	}

	// 在外部快照事务内调用 Channels 必须绕过进程内缓存，保持快照隔离语义。
	err = store.WithSnapshot(ctx, func(sCtx context.Context, _ *sql.Tx) error {
		before, err := reader.Channels(sCtx)
		if err != nil || len(before) != 1 {
			return fmt.Errorf("in-snapshot read failed: %#v (%v)", before, err)
		}
		// 另一连接撤回频道。
		if err := store.WithdrawChannel(ctx, ch.ID, "test"); err != nil {
			return err
		}
		// 外部快照仍应看到 1 个频道，且不得污染全局缓存。
		stillInSnap, err := reader.Channels(sCtx)
		if err != nil || len(stillInSnap) != 1 {
			return fmt.Errorf("snapshot isolation violated: %#v (%v)", stillInSnap, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// 快照结束后，正常请求必须看到撤回后的空列表。
	after, err := reader.Channels(ctx)
	if err != nil || len(after) != 0 {
		t.Fatalf("after withdraw Channels() = %#v (%v), want empty", after, err)
	}
}

func TestPublicChannelsCoveringIndexExplainAndBenchmark(t *testing.T) {
	store := isolatedWikiStore(t)
	ctx := t.Context()
	if err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}

	totalRevisions := 600
	if raw := strings.TrimSpace(os.Getenv("WIKI_BENCH_REVISIONS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			totalRevisions = n
		}
	}
	const numChannels = 6
	perChannel := max(1, totalRevisions/numChannels)
	wideText := strings.Repeat("百科长正文内容用于模拟真实宽行记录。", 80) // ~4 KB

	for ci := range numChannels {
		ch, err := store.RegisterChannel(ctx, ChannelEntity{
			ID:        int64(920001 + ci),
			Title:     fmt.Sprintf("基准频道-%d", ci+1),
			Username:  fmt.Sprintf("bench_chan_%d", ci+1),
			Broadcast: true,
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		cfg := DefaultWikiConfig()
		cfg.Enabled = true
		cfg.Public = true
		if err := store.ConfigureChannel(ctx, ch.ID, cfg, "bench"); err != nil {
			t.Fatal(err)
		}
		pubID := NewID()
		if _, err := store.DB.ExecContext(ctx, `
			INSERT INTO wiki_publications (id, channel_id, profile, coverage, created_at, content_hash)
			VALUES (?, ?, '{}', '{}', UTC_TIMESTAMP(6), '')
		`, pubID, ch.ID); err != nil {
			t.Fatal(err)
		}

		// 批量构造文本源与图文源。
		at := NowUTC()
		for pi := range perChannel {
			msgID := int64(10000 + pi)
			srcID := Digest(ch.ID, "message", strconv.FormatInt(msgID, 10))
			srcHash := Digest(fmt.Sprintf("msg-%d-%d", ci, pi))
			chkID := Digest(srcID, srcHash, "0")
			if _, err := store.DB.ExecContext(ctx, `
				INSERT INTO wiki_sources
				(id, channel_id, source_type, external_id, message_id, body, original_length, content_hash,
				 created_at, edited_at, observed_at, verified, media_key)
				VALUES (?, ?, 'message', ?, ?, '正文来源', 4, ?, ?, ?, UTC_TIMESTAMP(6), TRUE, ?)
			`, srcID, ch.ID, strconv.FormatInt(msgID, 10), msgID, srcHash, at, at, fmt.Sprintf("mk-%d", pi)); err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB.ExecContext(ctx, `
				INSERT INTO wiki_chunks (id, source_id, content_hash, start_offset, end_offset)
				VALUES (?, ?, ?, 0, 4)
			`, chkID, srcID, srcHash); err != nil {
				t.Fatal(err)
			}

			evSrcID, evSrcHash, evChkID := srcID, srcHash, chkID
			if pi%5 == 0 {
				imgID := Digest(ch.ID, "image", strconv.FormatInt(msgID, 10))
				imgHash := Digest(fmt.Sprintf("img-%d-%d", ci, pi))
				imgChk := Digest(imgID, imgHash, "0")
				if _, err := store.DB.ExecContext(ctx, `
					INSERT INTO wiki_sources
					(id, channel_id, source_type, external_id, message_id, body, original_length, content_hash,
					 created_at, edited_at, observed_at, verified, media_key)
					VALUES (?, ?, 'image', ?, ?, '图片说明', 4, ?, ?, ?, UTC_TIMESTAMP(6), TRUE, ?)
				`, imgID, ch.ID, strconv.FormatInt(msgID, 10), msgID, imgHash, at, at, fmt.Sprintf("mk-%d", pi)); err != nil {
					t.Fatal(err)
				}
				if _, err := store.DB.ExecContext(ctx, `
					INSERT INTO wiki_chunks (id, source_id, content_hash, start_offset, end_offset)
					VALUES (?, ?, ?, 0, 4)
				`, imgChk, imgID, imgHash); err != nil {
					t.Fatal(err)
				}
				evSrcID, evSrcHash, evChkID = imgID, imgHash, imgChk
			}

			pageID := NewID()
			revID := NewID()
			docJSON := EncodeJSON(map[string]any{
				"title":  fmt.Sprintf("词条-%d-%d", ci, pi),
				"topic":  "默认主题",
				"claims": []map[string]any{{"text": wideText}},
			})
			if _, err := store.DB.ExecContext(ctx, `
				INSERT INTO wiki_pages (id, channel_id, entity_key, title, slug, kind, topic, updated_at)
				VALUES (?, ?, ?, ?, ?, 'Topic', '默认主题', UTC_TIMESTAMP(6))
			`, pageID, ch.ID, Digest(ch.ID, pageID), fmt.Sprintf("词条-%d-%d", ci, pi), pageID); err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB.ExecContext(ctx, `
				INSERT INTO wiki_page_revisions
				(id, channel_id, page_id, document, content_hash, search_text, approved, rejected, created_at)
				VALUES (?, ?, ?, ?, ?, ?, TRUE, FALSE, UTC_TIMESTAMP(6))
			`, revID, ch.ID, pageID, docJSON, Digest(docJSON), wideText); err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB.ExecContext(ctx, `
				INSERT INTO wiki_evidence (revision_id, source_id, source_hash, chunk_id, start_offset, end_offset)
				VALUES (?, ?, ?, ?, 0, 4)
			`, revID, evSrcID, evSrcHash, evChkID); err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB.ExecContext(ctx, `
				INSERT INTO wiki_publication_pages (publication_id, page_id, revision_id)
				VALUES (?, ?, ?)
			`, pubID, pageID, revID); err != nil {
				t.Fatal(err)
			}
		}

		if _, err := store.DB.ExecContext(ctx, "UPDATE wiki_channels SET published_revision=?, updated_at=DATE_ADD(UTC_TIMESTAMP(6), INTERVAL ? SECOND) WHERE id=?",
			pubID, ci, ch.ID); err != nil {
			t.Fatal(err)
		}
	}

	// 更新统计信息以便 MySQL 8.4 生成真实执行计划。
	for _, tbl := range []string{"wiki_channels", "wiki_publication_pages", "wiki_pages", "wiki_page_revisions", "wiki_evidence", "wiki_sources"} {
		_, _ = store.DB.ExecContext(ctx, "ANALYZE TABLE "+tbl)
	}

	// 1. 删除覆盖索引测无索引基线。
	if _, err := store.DB.ExecContext(ctx, "ALTER TABLE wiki_page_revisions DROP INDEX wiki_revision_visibility"); err != nil {
		t.Fatal(err)
	}
	baselineSQL := buildChannelsQuerySQL(pageJoinSQL, "UTC_TIMESTAMP(6)")
	baselineExplain := runExplainAnalyze(t, store.DB, baselineSQL)
	t.Logf("EXPLAIN ANALYZE [baseline without covering index]:\n%s", baselineExplain)

	t0 := time.Now()
	baselineRows, err := queryChannelsRows(ctx, store.DB, pageJoinSQL, "UTC_TIMESTAMP(6)")
	baselineElapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("baseline query failed: %v", err)
	}

	// 2. 通过 Store.Initialize 在线建回覆盖索引。
	if err := store.Initialize(ctx); err != nil {
		t.Fatalf("re-Initialize covering index failed: %v", err)
	}
	_, _ = store.DB.ExecContext(ctx, "ANALYZE TABLE wiki_page_revisions")

	// 2a. 记录不加索引提示时 MySQL 8.4 的默认选路。
	defaultKey, defaultExtra := explainRevisionAccess(t, store.DB, baselineSQL)
	t.Logf("MySQL 8.4 default choice with covering index (no hint): key=%q extra=%q", defaultKey, defaultExtra)

	// 2b. 验证 Channels() 专用 FORCE INDEX 确实走覆盖索引。
	hintedSQL := buildChannelsQuerySQL(channelsJoinSQL, "UTC_TIMESTAMP(6)")
	hintedKey, hintedExtra := explainRevisionAccess(t, store.DB, hintedSQL)
	t.Logf("MySQL 8.4 hinted Channels() plan: key=%q extra=%q", hintedKey, hintedExtra)
	if hintedKey != "wiki_revision_visibility" {
		t.Fatalf("expected revision lookup to use wiki_revision_visibility, got %q (extra=%q)", hintedKey, hintedExtra)
	}
	if !strings.Contains(strings.ToLower(hintedExtra), "using index") {
		t.Fatalf("expected covering index read (Using index), got extra=%q", hintedExtra)
	}
	hintedExplain := runExplainAnalyze(t, store.DB, hintedSQL)
	t.Logf("EXPLAIN ANALYZE [with wiki_revision_visibility FORCE INDEX]:\n%s", hintedExplain)

	// 3. 对比结果一致性并记录 4 组耗时。
	reader := NewPublicReader(store)

	t1 := time.Now()
	coldRows, err := reader.Channels(ctx)
	coldMissElapsed := time.Since(t1)
	if err != nil {
		t.Fatalf("cold cache miss failed: %v", err)
	}
	if !reflect.DeepEqual(coldRows, baselineRows) {
		t.Fatalf("covering index result differs from baseline:\ngot:  %#v\nwant: %#v", coldRows, baselineRows)
	}

	t2 := time.Now()
	hitRows, err := reader.Channels(ctx)
	cacheHitElapsed := time.Since(t2)
	if err != nil {
		t.Fatalf("cache hit failed: %v", err)
	}
	if !reflect.DeepEqual(hitRows, baselineRows) {
		t.Fatalf("cache hit result differs from baseline")
	}

	_, etag, err := reader.ChannelsPayload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t3 := time.Now()
	_, etag2, err := reader.ChannelsPayload(ctx)
	condElapsed := time.Since(t3)
	if err != nil || etag2 != etag {
		t.Fatalf("conditional payload failed: etag=%q/%q err=%v", etag, etag2, err)
	}

	t.Logf("Benchmark (%d revisions, %d channels): baseline_uncached=%v, indexed_cache_miss=%v, cache_hit=%v, conditional_etag_check=%v",
		numChannels*perChannel, numChannels, baselineElapsed, coldMissElapsed, cacheHitElapsed, condElapsed)
}

func runExplainAnalyze(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	var plan string
	if err := db.QueryRowContext(t.Context(), "EXPLAIN ANALYZE "+query).Scan(&plan); err != nil {
		t.Fatalf("EXPLAIN ANALYZE failed: %v", err)
	}
	return plan
}

func explainRevisionAccess(t *testing.T, db *sql.DB, query string) (string, string) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "EXPLAIN "+query)
	if err != nil {
		t.Fatalf("EXPLAIN failed: %v", err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		rowMap := map[string]string{}
		for i, col := range cols {
			switch v := vals[i].(type) {
			case []byte:
				rowMap[strings.ToLower(col)] = string(v)
			case string:
				rowMap[strings.ToLower(col)] = v
			}
		}
		if rowMap["table"] == "r" {
			return rowMap["key"], rowMap["extra"]
		}
	}
	t.Fatalf("EXPLAIN did not contain alias r")
	return "", ""
}

// seedPublishedWikiPage 插入一个带有指定来源类型（"text" 或 "image"）的已发布词条，返回 pageID / revisionID / sourceID / parentSourceID。
func seedPublishedWikiPage(t *testing.T, store *Store, channelID, topic, kind string, msgID int64) (pageID, revID, sourceID, parentID string) {
	t.Helper()
	ctx := t.Context()
	at := NowUTC()
	mediaKey := ""
	if kind == "image" {
		mediaKey = fmt.Sprintf("photo-%d", msgID)
	}
	parentID = Digest(channelID, "message", strconv.FormatInt(msgID, 10))
	parentBody := fmt.Sprintf("频道消息 %d", msgID)
	parentHash := Digest(parentBody, nilIfEmpty(mediaKey))
	parentChunk := Digest(parentID, parentHash, "0")
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_sources
		(id, channel_id, source_type, external_id, message_id, body, original_length, content_hash,
		 created_at, edited_at, observed_at, verified, media_key)
		VALUES (?, ?, 'message', ?, ?, ?, ?, ?, ?, ?, UTC_TIMESTAMP(6), TRUE, ?)
	`, parentID, channelID, strconv.FormatInt(msgID, 10), msgID, parentBody, utf8.RuneCountInString(parentBody), parentHash, at, at, nilIfEmpty(mediaKey)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_chunks (id, source_id, content_hash, start_offset, end_offset)
		VALUES (?, ?, ?, 0, ?)
	`, parentChunk, parentID, parentHash, utf8.RuneCountInString(parentBody)); err != nil {
		t.Fatal(err)
	}

	sourceID, sourceHash, chunkID := parentID, parentHash, parentChunk
	if kind == "image" {
		sourceID = Digest(channelID, "image", strconv.FormatInt(msgID, 10))
		imgBody := fmt.Sprintf("[Image OCR] 海报 %d", msgID)
		sourceHash = Digest(imgBody, mediaKey)
		chunkID = Digest(sourceID, sourceHash, "0")
		if _, err := store.DB.ExecContext(ctx, `
			INSERT INTO wiki_sources
			(id, channel_id, source_type, external_id, message_id, body, original_length, content_hash,
			 created_at, edited_at, observed_at, verified, media_key)
			VALUES (?, ?, 'image', ?, ?, ?, ?, ?, ?, ?, UTC_TIMESTAMP(6), TRUE, ?)
		`, sourceID, channelID, strconv.FormatInt(msgID, 10), msgID, imgBody, utf8.RuneCountInString(imgBody), sourceHash, at, at, mediaKey); err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB.ExecContext(ctx, `
			INSERT INTO wiki_chunks (id, source_id, content_hash, start_offset, end_offset)
			VALUES (?, ?, ?, 0, ?)
		`, chunkID, sourceID, sourceHash, utf8.RuneCountInString(imgBody)); err != nil {
			t.Fatal(err)
		}
	}

	pageID = NewID()
	revID = NewID()
	docBytes, _ := json.Marshal(map[string]any{"title": "词条-" + pageID[:6], "topic": topic, "claims": []any{}})
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_pages (id, channel_id, entity_key, title, slug, kind, topic, updated_at)
		VALUES (?, ?, ?, ?, ?, 'Topic', ?, UTC_TIMESTAMP(6))
	`, pageID, channelID, Digest(channelID, pageID), "词条-"+pageID[:6], pageID, topic); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_page_revisions
		(id, channel_id, page_id, document, content_hash, search_text, approved, rejected, created_at)
		VALUES (?, ?, ?, ?, ?, '正文', TRUE, FALSE, UTC_TIMESTAMP(6))
	`, revID, channelID, pageID, string(docBytes), Digest(string(docBytes))); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_evidence (revision_id, source_id, source_hash, chunk_id, start_offset, end_offset)
		VALUES (?, ?, ?, ?, 0, 4)
	`, revID, sourceID, sourceHash, chunkID); err != nil {
		t.Fatal(err)
	}

	var pubID sql.NullString
	err := store.DB.QueryRowContext(ctx, "SELECT published_revision FROM wiki_channels WHERE id=?", channelID).Scan(&pubID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	newPubID := NewID()
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_publications (id, channel_id, profile, coverage, created_at, content_hash)
		VALUES (?, ?, '{}', '{}', UTC_TIMESTAMP(6), '')
	`, newPubID, channelID); err != nil {
		t.Fatal(err)
	}
	if pubID.Valid && pubID.String != "" {
		if _, err := store.DB.ExecContext(ctx, `
			INSERT INTO wiki_publication_pages (publication_id, page_id, revision_id)
			SELECT ?, page_id, revision_id FROM wiki_publication_pages WHERE publication_id=?
		`, newPubID, pubID.String); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_publication_pages (publication_id, page_id, revision_id) VALUES (?, ?, ?)
	`, newPubID, pageID, revID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, `
		UPDATE wiki_channels SET published_revision=?, updated_at=UTC_TIMESTAMP(6) WHERE id=?
	`, newPubID, channelID); err != nil {
		t.Fatal(err)
	}
	return pageID, revID, sourceID, parentID
}
