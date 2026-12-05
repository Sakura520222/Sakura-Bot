// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
	"github.com/go-sql-driver/mysql"
)

// ────────────────────────────── 轻量假 SQL 驱动（纯 Go 验证 HTTP + 缓存 + ETag） ──────────────────────────────

type fakeChannelsRow struct {
	id           string
	title        string
	username     string
	coverage     string
	updatedAt    time.Time
	pubRev       string
	sourceGen    int64
	hiddenTopics string
	pageCount    int64
}

type fakeChannelsBackend struct {
	mu           sync.Mutex
	rows         []fakeChannelsRow
	failState    bool
	failSnapshot bool
	stateQueries atomic.Int32
	heavyQueries atomic.Int32
}

type fakeChannelsDriver struct {
	mu       sync.Mutex
	backends map[string]*fakeChannelsBackend
}

var (
	fakeWikiDriverOnce sync.Once
	fakeWikiDriver     = &fakeChannelsDriver{backends: map[string]*fakeChannelsBackend{}}
)

func openFakeWikiChannelsDB(t *testing.T, backend *fakeChannelsBackend) *sql.DB {
	t.Helper()
	fakeWikiDriverOnce.Do(func() {
		sql.Register("fake_wiki_channels_mysql", fakeWikiDriver)
	})
	dsn := fmt.Sprintf("case-%d", time.Now().UnixNano())
	fakeWikiDriver.mu.Lock()
	fakeWikiDriver.backends[dsn] = backend
	fakeWikiDriver.mu.Unlock()
	t.Cleanup(func() {
		fakeWikiDriver.mu.Lock()
		delete(fakeWikiDriver.backends, dsn)
		fakeWikiDriver.mu.Unlock()
	})
	db, err := sql.Open("fake_wiki_channels_mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func (d *fakeChannelsDriver) Open(name string) (driver.Conn, error) {
	d.mu.Lock()
	b := d.backends[name]
	d.mu.Unlock()
	if b == nil {
		return nil, errors.New("unknown fake backend")
	}
	return &fakeChannelsConn{backend: b}, nil
}

type fakeChannelsConn struct {
	backend *fakeChannelsBackend
}

func (c *fakeChannelsConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakeChannelsConn) Close() error                        { return nil }
func (c *fakeChannelsConn) Begin() (driver.Tx, error)           { return fakeChannelsTx{}, nil }
func (c *fakeChannelsConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return fakeChannelsTx{}, nil
}

func (c *fakeChannelsConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	q := strings.TrimSpace(query)
	if strings.EqualFold(q, "SELECT UTC_TIMESTAMP(6)") {
		return &fakeRows{
			cols: []string{"UTC_TIMESTAMP(6)"},
			data: [][]driver.Value{{time.Now().UTC()}},
		}, nil
	}
	c.backend.mu.Lock()
	defer c.backend.mu.Unlock()

	if strings.Contains(q, "COUNT(p.id) AS page_count") {
		c.backend.heavyQueries.Add(1)
		if c.backend.failSnapshot {
			return nil, errors.New("injected snapshot query error")
		}
		var out [][]driver.Value
		for _, r := range c.backend.rows {
			if r.pageCount <= 0 {
				continue
			}
			out = append(out, []driver.Value{
				r.id, r.title, r.username, r.coverage, r.updatedAt, r.pubRev, r.pageCount,
			})
		}
		return &fakeRows{
			cols: []string{"id", "title", "username", "coverage", "updated_at", "published_revision", "page_count"},
			data: out,
		}, nil
	}

	if strings.Contains(q, "hidden_topics") {
		c.backend.stateQueries.Add(1)
		if c.backend.failState {
			return nil, errors.New("injected state query error")
		}
		var out [][]driver.Value
		for _, r := range c.backend.rows {
			out = append(out, []driver.Value{
				r.id, r.title, r.username, []byte(r.coverage), r.updatedAt, r.pubRev, r.sourceGen, r.hiddenTopics,
			})
		}
		return &fakeRows{
			cols: []string{"id", "title", "username", "coverage", "updated_at", "published_revision", "source_generation", "hidden_topics"},
			data: out,
		}, nil
	}
	return nil, fmt.Errorf("unexpected fake query: %s", q)
}

type fakeChannelsTx struct{}

func (fakeChannelsTx) Commit() error   { return nil }
func (fakeChannelsTx) Rollback() error { return nil }

type fakeRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestPublicWikiNoStoreSuppressesConditionalCache(t *testing.T) {
	server := New(Deps{Config: webTestConfig(t), Logger: webTestLogger()})
	h := server.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"items": []string{"approved"}})
	}))
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		r := httptest.NewRequest(method, publicChannelSearchPath, nil)
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("ETag") != "" {
			t.Fatalf("%s returned status %d and headers %v", method, w.Code, w.Header())
		}
		if (method == http.MethodHead && w.Body.Len() != 0) || (method == http.MethodGet && !strings.Contains(w.Body.String(), "approved")) {
			t.Fatalf("%s returned unexpected body %q", method, w.Body.String())
		}
	}
}

func TestPublicWikiChannelsCachingConditionalAndFailures(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	backend := &fakeChannelsBackend{
		rows: []fakeChannelsRow{
			{
				id:           "1001",
				title:        "科技频道",
				username:     "tech_chan",
				coverage:     `{"status":"accessible","indexed":12}`,
				updatedAt:    now,
				pubRev:       "pub1",
				sourceGen:    1,
				hiddenTopics: `[]`,
				pageCount:    5,
			},
		},
	}
	sqlDB := openFakeWikiChannelsDB(t, backend)
	reader := wiki.NewPublicReader(wiki.NewStore(sqlDB))
	server := New(Deps{Config: webTestConfig(t), WikiReader: reader, Logger: webTestLogger()})

	// 1. 冷请求：跑一次重查询，返回 200 与弱 ETag。
	w1 := webTestResponse(t, server, "GET", "/api/public/wiki/channels", "", "", http.StatusOK)
	etag1 := w1.Header().Get("ETag")
	if !strings.HasPrefix(etag1, `W/"`) || w1.Header().Get("Cache-Control") != "private, no-cache, must-revalidate" {
		t.Fatalf("unexpected cache headers: %v", w1.Header())
	}
	if w1.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(w1.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("missing security headers: %v", w1.Header())
	}
	if backend.heavyQueries.Load() != 1 {
		t.Fatalf("heavyQueries = %d, want 1", backend.heavyQueries.Load())
	}

	// 2. 热缓存 GET 与 HEAD，以及带匹配 If-None-Match 的条件请求：全部不触发重查询。
	w2 := webTestResponse(t, server, "GET", "/api/public/wiki/channels", "", "", http.StatusOK)
	if w2.Body.String() != w1.Body.String() || w2.Header().Get("ETag") != etag1 {
		t.Fatalf("warm response mismatch: body=%s etag=%s", w2.Body.String(), w2.Header().Get("ETag"))
	}
	wHead := webTestResponse(t, server, "HEAD", "/api/public/wiki/channels", "", "", http.StatusOK)
	if wHead.Body.Len() != 0 || wHead.Header().Get("ETag") != etag1 {
		t.Fatalf("HEAD response = %d body=%d etag=%s", wHead.Code, wHead.Body.Len(), wHead.Header().Get("ETag"))
	}
	for _, method := range []string{"GET", "HEAD"} {
		req := httptest.NewRequest(method, "/api/public/wiki/channels", nil)
		req.Header.Set("If-None-Match", etag1)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("ETag") != etag1 ||
			rec.Header().Get("Cache-Control") != "private, no-cache, must-revalidate" {
			t.Fatalf("%s 304 mismatch: code=%d body=%q headers=%v", method, rec.Code, rec.Body.String(), rec.Header())
		}
	}
	if backend.heavyQueries.Load() != 1 {
		t.Fatalf("cache hits & 304 must not trigger heavy query, got %d", backend.heavyQueries.Load())
	}

	// 3. 数据库状态检查失败：即便带旧 ETag，也必须返回 500 + no-store，绝不返回旧数据或 304。
	backend.mu.Lock()
	backend.failState = true
	backend.mu.Unlock()
	reqErr := httptest.NewRequest("GET", "/api/public/wiki/channels", nil)
	reqErr.Header.Set("If-None-Match", etag1)
	recErr := httptest.NewRecorder()
	server.ServeHTTP(recErr, reqErr)
	if recErr.Code != http.StatusInternalServerError || recErr.Header().Get("Cache-Control") != "no-store" || recErr.Header().Get("ETag") != "" {
		t.Fatalf("state failure must return 500 no-store without ETag: code=%d headers=%v", recErr.Code, recErr.Header())
	}
	backend.mu.Lock()
	backend.failState = false
	backend.mu.Unlock()

	// 4. 变更提交后带旧 ETag 请求：必须返回 200 与新数据，不得错误返回 304。
	backend.mu.Lock()
	backend.rows[0].sourceGen++
	backend.rows[0].pageCount = 4
	backend.mu.Unlock()
	reqAfter := httptest.NewRequest("GET", "/api/public/wiki/channels", nil)
	reqAfter.Header.Set("If-None-Match", etag1)
	recAfter := httptest.NewRecorder()
	server.ServeHTTP(recAfter, reqAfter)
	if recAfter.Code != http.StatusOK {
		t.Fatalf("post-change request with old ETag returned %d, want 200", recAfter.Code)
	}
	if recAfter.Header().Get("ETag") == etag1 || !strings.Contains(recAfter.Body.String(), `"page_count":4`) {
		t.Fatalf("unexpected post-change response: etag=%s body=%s", recAfter.Header().Get("ETag"), recAfter.Body.String())
	}
	if backend.heavyQueries.Load() != 2 {
		t.Fatalf("expected 1 recompute after state change, heavyQueries=%d", backend.heavyQueries.Load())
	}

	// 5. 有效空列表 [] 缓存与 304。
	backend.mu.Lock()
	backend.rows[0].sourceGen++
	backend.rows[0].pageCount = 0
	backend.mu.Unlock()
	wEmpty := webTestResponse(t, server, "GET", "/api/public/wiki/channels", "", "", http.StatusOK)
	if strings.TrimSpace(wEmpty.Body.String()) != "[]" {
		t.Fatalf("expected [], got %s", wEmpty.Body.String())
	}
	emptyETag := wEmpty.Header().Get("ETag")
	reqEmptyCond := httptest.NewRequest("GET", "/api/public/wiki/channels", nil)
	reqEmptyCond.Header.Set("If-None-Match", emptyETag)
	recEmptyCond := httptest.NewRecorder()
	server.ServeHTTP(recEmptyCond, reqEmptyCond)
	if recEmptyCond.Code != http.StatusNotModified || backend.heavyQueries.Load() != 3 {
		t.Fatalf("empty result cache hit failed: code=%d heavyQueries=%d", recEmptyCond.Code, backend.heavyQueries.Load())
	}
}

// ────────────────────────────── MySQL 集成可见性与撤回测试 ──────────────────────────────

func isolatedMySQLWikiStore(t *testing.T) *wiki.Store {
	t.Helper()
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN is not configured for integration tests")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := "sakura_webapi_wiki_" + wiki.NewID()[:12]
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = admin.ExecContext(ctx, "DROP DATABASE `"+name+"`")
	})
	cfg.DBName = name
	data, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	store := wiki.NewStore(data)
	if err := store.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	return store
}

type seededPage struct {
	pageID   string
	revID    string
	sourceID string
	parentID string
	msgID    int64
}

func seedWebAPIPublishedPage(t *testing.T, store *wiki.Store, channelID, topic, kind string, msgID int64) seededPage {
	t.Helper()
	ctx := t.Context()
	at := wiki.NowUTC()
	var mediaKey any
	if kind == "image" {
		mediaKey = fmt.Sprintf("img-%d", msgID)
	}
	parentID := wiki.Digest(channelID, "message", strconv.FormatInt(msgID, 10))
	parentBody := fmt.Sprintf("父帖消息 %d", msgID)
	parentHash := wiki.Digest(parentBody, mediaKey)
	parentChunk := wiki.Digest(parentID, parentHash, "0")
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_sources
		(id, channel_id, source_type, external_id, message_id, body, original_length, content_hash,
		 created_at, edited_at, observed_at, verified, media_key)
		VALUES (?, ?, 'message', ?, ?, ?, ?, ?, ?, ?, UTC_TIMESTAMP(6), TRUE, ?)
	`, parentID, channelID, strconv.FormatInt(msgID, 10), msgID, parentBody, utf8.RuneCountInString(parentBody), parentHash, at, at, mediaKey); err != nil {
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
		sourceID = wiki.Digest(channelID, "image", strconv.FormatInt(msgID, 10))
		imgBody := fmt.Sprintf("[Image OCR] 图片 %d", msgID)
		sourceHash = wiki.Digest(imgBody, mediaKey)
		chunkID = wiki.Digest(sourceID, sourceHash, "0")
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

	pageID := wiki.NewID()
	revID := wiki.NewID()
	doc := wiki.EncodeJSON(map[string]any{"title": "词条-" + pageID[:6], "topic": topic, "claims": []any{}})
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_pages (id, channel_id, entity_key, title, slug, kind, topic, updated_at)
		VALUES (?, ?, ?, ?, ?, 'Topic', ?, UTC_TIMESTAMP(6))
	`, pageID, channelID, wiki.Digest(channelID, pageID), "词条-"+pageID[:6], pageID, topic); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_page_revisions
		(id, channel_id, page_id, document, content_hash, search_text, approved, rejected, created_at)
		VALUES (?, ?, ?, ?, ?, '正文', TRUE, FALSE, UTC_TIMESTAMP(6))
	`, revID, channelID, pageID, doc, wiki.Digest(doc)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_evidence (revision_id, source_id, source_hash, chunk_id, start_offset, end_offset)
		VALUES (?, ?, ?, ?, 0, 4)
	`, revID, sourceID, sourceHash, chunkID); err != nil {
		t.Fatal(err)
	}

	var prevPub sql.NullString
	_ = store.DB.QueryRowContext(ctx, "SELECT published_revision FROM wiki_channels WHERE id=?", channelID).Scan(&prevPub)
	newPub := wiki.NewID()
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_publications (id, channel_id, profile, coverage, created_at, content_hash)
		VALUES (?, ?, '{}', '{}', UTC_TIMESTAMP(6), '')
	`, newPub, channelID); err != nil {
		t.Fatal(err)
	}
	if prevPub.Valid && prevPub.String != "" {
		if _, err := store.DB.ExecContext(ctx, `
			INSERT INTO wiki_publication_pages (publication_id, page_id, revision_id)
			SELECT ?, page_id, revision_id FROM wiki_publication_pages WHERE publication_id=?
		`, newPub, prevPub.String); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB.ExecContext(ctx, `
		INSERT INTO wiki_publication_pages (publication_id, page_id, revision_id) VALUES (?, ?, ?)
	`, newPub, pageID, revID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, `
		UPDATE wiki_channels SET published_revision=?, updated_at=UTC_TIMESTAMP(6) WHERE id=?
	`, newPub, channelID); err != nil {
		t.Fatal(err)
	}
	return seededPage{pageID: pageID, revID: revID, sourceID: sourceID, parentID: parentID, msgID: msgID}
}

func fetchChannelsWithETag(t *testing.T, server http.Handler, ifNoneMatch string) (int, string, []map[string]any) {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/public/wiki/channels", nil)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code == http.StatusNotModified {
		return rec.Code, rec.Header().Get("ETag"), nil
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/public/wiki/channels status=%d body=%s", rec.Code, rec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("invalid json %s: %v", rec.Body.String(), err)
	}
	return rec.Code, rec.Header().Get("ETag"), items
}

func channelPageCountMap(items []map[string]any) map[string]int {
	out := make(map[string]int, len(items))
	for _, it := range items {
		id, _ := it["id"].(string)
		cnt, _ := it["page_count"].(float64)
		out[id] = int(cnt)
	}
	return out
}

func TestPublicWikiChannelsMySQLVisibilityAndRevocations(t *testing.T) {
	store := isolatedMySQLWikiStore(t)
	ctx := t.Context()
	knowledge := wiki.NewKnowledge(store)
	reader := wiki.NewPublicReader(store)
	server := New(Deps{Config: webTestConfig(t), WikiReader: reader, WikiStore: store, Logger: webTestLogger()})

	makeChannel := func(id int64, title, username string) *wiki.ChannelRecord {
		ch, err := store.RegisterChannel(ctx, wiki.ChannelEntity{ID: id, Title: title, Username: username, Broadcast: true}, "")
		if err != nil {
			t.Fatal(err)
		}
		cfg := wiki.DefaultWikiConfig()
		cfg.Enabled = true
		cfg.Public = true
		if err := store.ConfigureChannel(ctx, ch.ID, cfg, "test"); err != nil {
			t.Fatal(err)
		}
		return ch
	}

	chA := makeChannel(930001, "主频道A", "wiki_rev_a")
	chB := makeChannel(930002, "私有测试频道B", "wiki_rev_b")
	chC := makeChannel(930003, "过期测试频道C", "wiki_rev_c")

	// 频道 A 种 5 个词条：分别测试隐藏主题、隐藏页面、拒绝修订、撤销文本来源、图片父帖失效。
	_ = seedWebAPIPublishedPage(t, store, chA.ID, "隐藏主题", "text", 101)
	pHide := seedWebAPIPublishedPage(t, store, chA.ID, "公开主题", "text", 102)
	pReject := seedWebAPIPublishedPage(t, store, chA.ID, "公开主题", "text", 103)
	pSrc := seedWebAPIPublishedPage(t, store, chA.ID, "公开主题", "text", 104)
	pImg := seedWebAPIPublishedPage(t, store, chA.ID, "公开主题", "image", 105)
	_ = seedWebAPIPublishedPage(t, store, chB.ID, "公开主题", "text", 201)
	_ = seedWebAPIPublishedPage(t, store, chC.ID, "公开主题", "text", 301)

	// 预热缓存并确认 304 正常命中。
	code, etag, items := fetchChannelsWithETag(t, server, "")
	if code != http.StatusOK || len(items) != 3 {
		t.Fatalf("warmup got code=%d items=%v", code, items)
	}
	if counts := channelPageCountMap(items); counts[chA.ID] != 5 || counts[chB.ID] != 1 || counts[chC.ID] != 1 {
		t.Fatalf("unexpected initial counts: %v", counts)
	}
	if code304, _, _ := fetchChannelsWithETag(t, server, etag); code304 != http.StatusNotModified {
		t.Fatalf("expected 304 on warm cache, got %d", code304)
	}

	// 1. 转私有：频道 B 立刻从列表消失，带旧 ETag 不得返回 304。
	cfgB := wiki.DefaultWikiConfig()
	cfgB.Enabled = true
	cfgB.Public = false
	if err := store.ConfigureChannel(ctx, chB.ID, cfgB, "test"); err != nil {
		t.Fatal(err)
	}
	code, etag, items = fetchChannelsWithETag(t, server, etag)
	if code != http.StatusOK {
		t.Fatalf("private channel must invalidate ETag, got %d", code)
	}
	if counts := channelPageCountMap(items); len(counts) != 2 || counts[chB.ID] != 0 {
		t.Fatalf("private channel still visible: %v", counts)
	}

	// 2. 访问核验自然过期：将频道 C 的 verified_until 设为 3 秒后，等待 MySQL 时钟自然越过（无任何额外写入）。
	// 窗口留足 3 秒：CI 机器偶发卡顿时，下面「未过期前」的预热请求仍来得及在过期之前完成。
	if _, err := store.DB.ExecContext(ctx, "UPDATE wiki_channels SET verified_until=DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 3 SECOND) WHERE id=?", chC.ID); err != nil {
		t.Fatal(err)
	}
	// 先在未过期前预热一次，确保缓存里仍有 chC。
	_, etag, items = fetchChannelsWithETag(t, server, "")
	if counts := channelPageCountMap(items); counts[chC.ID] != 1 {
		t.Fatalf("chC should still be visible before expiry: %v", counts)
	}
	time.Sleep(3500 * time.Millisecond)
	code, etag, items = fetchChannelsWithETag(t, server, etag)
	if code != http.StatusOK {
		t.Fatalf("naturally expired channel must invalidate ETag, got %d", code)
	}
	if counts := channelPageCountMap(items); len(counts) != 1 || counts[chC.ID] != 0 {
		t.Fatalf("expired channel still visible: %v", counts)
	}

	// 3. 隐藏主题：频道 A 的 page_count 从 5 降为 4。
	cfgA := wiki.DefaultWikiConfig()
	cfgA.Enabled = true
	cfgA.Public = true
	cfgA.HiddenTopics = []string{"隐藏主题"}
	if err := store.ConfigureChannel(ctx, chA.ID, cfgA, "test"); err != nil {
		t.Fatal(err)
	}
	code, etag, items = fetchChannelsWithETag(t, server, etag)
	if code != http.StatusOK || channelPageCountMap(items)[chA.ID] != 4 {
		t.Fatalf("hidden topic did not update page_count to 4: code=%d counts=%v", code, channelPageCountMap(items))
	}

	// 4. 隐藏词条页面：page_count 降为 3。
	if err := knowledge.HidePage(ctx, chA.ID, pHide.pageID, true, "test"); err != nil {
		t.Fatal(err)
	}
	code, etag, items = fetchChannelsWithETag(t, server, etag)
	if code != http.StatusOK || channelPageCountMap(items)[chA.ID] != 3 {
		t.Fatalf("HidePage did not update page_count to 3: code=%d counts=%v", code, channelPageCountMap(items))
	}

	// 5. 拒绝修订（取消修订可见性）：page_count 降为 2。
	if _, err := knowledge.ReviewRevision(ctx, chA.ID, pReject.revID, false, "test"); err != nil {
		t.Fatal(err)
	}
	code, etag, items = fetchChannelsWithETag(t, server, etag)
	if code != http.StatusOK || channelPageCountMap(items)[chA.ID] != 2 {
		t.Fatalf("reject revision did not update page_count to 2: code=%d counts=%v", code, channelPageCountMap(items))
	}

	// 6. 撤销文本证据来源：page_count 降为 1。
	if err := store.ExcludeSource(ctx, chA.ID, pSrc.sourceID, "test"); err != nil {
		t.Fatal(err)
	}
	code, etag, items = fetchChannelsWithETag(t, server, etag)
	if code != http.StatusOK || channelPageCountMap(items)[chA.ID] != 1 {
		t.Fatalf("ExcludeSource did not update page_count to 1: code=%d counts=%v", code, channelPageCountMap(items))
	}

	// 7. 频道元数据更新（title / username / coverage / updated_at）：带旧 ETag 必须返回新元数据。
	if _, err := store.RegisterChannel(ctx, wiki.ChannelEntity{ID: 930001, Title: "主频道A-改名", Username: "wiki_rev_a2", Broadcast: true}, ""); err != nil {
		t.Fatal(err)
	}
	code, etag, items = fetchChannelsWithETag(t, server, etag)
	if code != http.StatusOK || len(items) != 1 || items[0]["title"] != "主频道A-改名" || items[0]["username"] != "wiki_rev_a2" {
		t.Fatalf("metadata refresh missed cache invalidation: code=%d items=%v", code, items)
	}
	if _, err := store.DB.ExecContext(ctx, `UPDATE wiki_channels SET coverage='{"status":"accessible","indexed":77}' WHERE id=?`, chA.ID); err != nil {
		t.Fatal(err)
	}
	code, etag, items = fetchChannelsWithETag(t, server, etag)
	if code != http.StatusOK || len(items) != 1 {
		t.Fatalf("coverage update missed cache invalidation: code=%d items=%v", code, items)
	}
	if cov, ok := items[0]["coverage"].(map[string]any); !ok || cov["indexed"] != float64(77) {
		t.Fatalf("coverage field not refreshed: %#v", items[0]["coverage"])
	}

	// 8. 图片父帖失效：仅隐藏图片对应的父消息（不动图片源本身），唯一剩余词条失效，频道 A 应从列表彻底移除并返回 []。
	if err := store.ExcludeSource(ctx, chA.ID, pImg.parentID, "test"); err != nil {
		t.Fatal(err)
	}
	code, etag, items = fetchChannelsWithETag(t, server, etag)
	if code != http.StatusOK || len(items) != 0 {
		t.Fatalf("image parent invalidation did not remove channel A: code=%d items=%v", code, items)
	}
	// 空列表同样支持缓存与 304。
	if code304, _, _ := fetchChannelsWithETag(t, server, etag); code304 != http.StatusNotModified {
		t.Fatalf("expected 304 for cached empty list, got %d", code304)
	}
}
