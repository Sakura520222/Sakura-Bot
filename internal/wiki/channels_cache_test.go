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
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func sampleChannelRows(id, title string, pageCount int) []map[string]any {
	return []map[string]any{
		{
			"id":             id,
			"title":          title,
			"username":       "chan_" + id,
			"coverage":       PublicCoverage(map[string]any{"status": "accessible", "indexed": float64(10), "missing_ranges": []any{"1-2"}}),
			"updated_at":     "2026-11-24T12:00:00Z",
			"publication_id": "pub_" + id,
			"page_count":     pageCount,
			"url":            "/wiki/" + id,
		},
	}
}

func TestChannelsCacheHitMissDefensiveCopyAndEmpty(t *testing.T) {
	var stateCalls, snapshotCalls atomic.Int32
	currentState := channelsState{key: "v1", visibleCount: 1, cacheable: true}
	currentRows := sampleChannelRows("1001", "频道一", 5)

	reader := NewPublicReader(nil)
	reader.channelsStateHook = func(ctx context.Context) (channelsState, error) {
		stateCalls.Add(1)
		return currentState, nil
	}
	reader.channelsSnapshotHook = func(ctx context.Context) (channelsState, []map[string]any, error) {
		snapshotCalls.Add(1)
		return currentState, cloneChannelRows(currentRows), nil
	}

	first, err := reader.Channels(t.Context())
	if err != nil {
		t.Fatalf("first Channels() error = %v", err)
	}
	if snapshotCalls.Load() != 1 || stateCalls.Load() != 1 {
		t.Fatalf("expected 1 state + 1 snapshot call, got state=%d snapshot=%d", stateCalls.Load(), snapshotCalls.Load())
	}

	// 篡改返回结果的顶层与嵌套字段，确认不会污染缓存。
	first[0]["title"] = "mutated"
	first[0]["coverage"].(map[string]any)["status"] = "mutated"
	first[0]["coverage"].(map[string]any)["missing_ranges"].([]any)[0] = "999"

	second, err := reader.Channels(t.Context())
	if err != nil {
		t.Fatalf("second Channels() error = %v", err)
	}
	if snapshotCalls.Load() != 1 || stateCalls.Load() != 2 {
		t.Fatalf("expected cache hit without heavy query, got state=%d snapshot=%d", stateCalls.Load(), snapshotCalls.Load())
	}
	if !reflect.DeepEqual(second, currentRows) {
		t.Fatalf("cache hit result corrupted: got %#v, want %#v", second, currentRows)
	}

	// 篡改 ChannelsPayload 返回的字节切片，确认不影响后续读取。
	body1, etag1, err := reader.ChannelsPayload(t.Context())
	if err != nil {
		t.Fatalf("ChannelsPayload() error = %v", err)
	}
	if snapshotCalls.Load() != 1 {
		t.Fatalf("payload hit should not trigger snapshot query, got %d", snapshotCalls.Load())
	}
	origBody := string(body1)
	body1[0] = 'X'
	body2, etag2, err := reader.ChannelsPayload(t.Context())
	if err != nil {
		t.Fatalf("second ChannelsPayload() error = %v", err)
	}
	if string(body2) != origBody || etag2 != etag1 {
		t.Fatalf("cached payload mutated: got %q / %q, want %q / %q", string(body2), etag2, origBody, etag1)
	}

	// 有效空结果（有可见频道但 0 个可见词条）：首次填充后命中缓存。
	currentState = channelsState{key: "v-empty-pages", visibleCount: 1, cacheable: true}
	currentRows = []map[string]any{}
	empty1, err := reader.Channels(t.Context())
	if err != nil {
		t.Fatalf("empty pages Channels() error = %v", err)
	}
	if empty1 == nil || len(empty1) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", empty1)
	}
	empty2, err := reader.Channels(t.Context())
	if err != nil {
		t.Fatalf("cached empty pages Channels() error = %v", err)
	}
	if len(empty2) != 0 || snapshotCalls.Load() != 2 {
		t.Fatalf("expected empty result cached (snapshotCalls=2), got len=%d snapshotCalls=%d", len(empty2), snapshotCalls.Load())
	}

	// 0 个可见频道：直接命中快速空路径，无需启动重查询。
	currentState = channelsState{key: "v-zero-channels", visibleCount: 0, cacheable: true}
	zero1, err := reader.Channels(t.Context())
	if err != nil || zero1 == nil || len(zero1) != 0 {
		t.Fatalf("zero visible channels failed: rows=%#v err=%v", zero1, err)
	}
	zero2, err := reader.Channels(t.Context())
	if err != nil || len(zero2) != 0 || snapshotCalls.Load() != 2 {
		t.Fatalf("zero visible channels should never run heavy query, snapshotCalls=%d", snapshotCalls.Load())
	}
}

func TestChannelsCacheSingleflightDedup(t *testing.T) {
	var snapshotCalls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	state := channelsState{key: "v-concurrent", visibleCount: 2, cacheable: true}
	want := sampleChannelRows("2001", "并发频道", 42)

	reader := NewPublicReader(nil)
	reader.channelsStateHook = func(ctx context.Context) (channelsState, error) {
		return state, nil
	}
	reader.channelsSnapshotHook = func(ctx context.Context) (channelsState, []map[string]any, error) {
		if snapshotCalls.Add(1) == 1 {
			close(started)
		}
		<-release
		return state, cloneChannelRows(want), nil
	}

	const concurrency = 20
	var wg sync.WaitGroup
	errs := make([]error, concurrency)
	results := make([][]map[string]any, concurrency)
	for i := range concurrency {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = reader.Channels(t.Context())
		}(i)
	}

	<-started
	// 给其他 goroutine 充分机会汇合到同一 flight。
	time.Sleep(30 * time.Millisecond)
	close(release)
	wg.Wait()

	if snapshotCalls.Load() != 1 {
		t.Fatalf("same-version concurrent calls ran heavy query %d times, want 1", snapshotCalls.Load())
	}
	for i := range concurrency {
		if errs[i] != nil {
			t.Fatalf("caller %d failed: %v", i, errs[i])
		}
		if !reflect.DeepEqual(results[i], want) {
			t.Fatalf("caller %d got %#v, want %#v", i, results[i], want)
		}
	}
}

func TestChannelsCacheConcurrentRevocationDoesNotWaitOrOverwrite(t *testing.T) {
	for _, maxEntries := range []int{16, 1} {
		t.Run(fmt.Sprintf("maxEntries=%d", maxEntries), func(t *testing.T) {
			var mu sync.Mutex
			state := channelsState{key: "v1", visibleCount: 1, cacheable: true}
			v1Started := make(chan struct{})
			v1Release := make(chan struct{})
			var v1Calls, v2Calls atomic.Int32

			reader := NewPublicReader(nil)
			reader.channelsCache = newChannelsCache(maxEntries, 5*time.Second)
			reader.channelsStateHook = func(ctx context.Context) (channelsState, error) {
				mu.Lock()
				defer mu.Unlock()
				return state, nil
			}
			reader.channelsSnapshotHook = func(ctx context.Context) (channelsState, []map[string]any, error) {
				mu.Lock()
				cur := state
				mu.Unlock()
				if cur.key == "v1" {
					v1Calls.Add(1)
					close(v1Started)
					<-v1Release
					return channelsState{key: "v1", visibleCount: 1, cacheable: true}, sampleChannelRows("1", "旧版本", 10), nil
				}
				v2Calls.Add(1)
				return channelsState{key: "v2", visibleCount: 1, cacheable: true}, sampleChannelRows("1", "新版本", 9), nil
			}

			// 请求 A 启动慢查询（v1）。
			aDone := make(chan []map[string]any, 1)
			aErr := make(chan error, 1)
			go func() {
				rows, err := reader.Channels(t.Context())
				aDone <- rows
				aErr <- err
			}()
			<-v1Started

			// 撤回提交，状态切换到 v2。
			mu.Lock()
			state = channelsState{key: "v2", visibleCount: 1, cacheable: true}
			mu.Unlock()

			// 请求 B 在 A 未完成前发起，不得阻塞在 v1，也不能命中 v1。
			bCtx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			bRows, err := reader.Channels(bCtx)
			if err != nil {
				t.Fatalf("request B failed while A was in flight: %v", err)
			}
			if len(bRows) != 1 || bRows[0]["page_count"] != 9 {
				t.Fatalf("request B got stale data: %#v", bRows)
			}

			// 放行旧查询 A，确认 A 完成后不会覆盖或挤出 v2。
			close(v1Release)
			if err := <-aErr; err != nil {
				t.Fatalf("request A failed: %v", err)
			}
			<-aDone

			// 再次请求 v2，应当直接命中 v2 缓存（不再重跑 v2 查询）。
			cRows, err := reader.Channels(t.Context())
			if err != nil {
				t.Fatalf("request C failed: %v", err)
			}
			if len(cRows) != 1 || cRows[0]["page_count"] != 9 {
				t.Fatalf("request C did not receive v2: %#v", cRows)
			}
			if v2Calls.Load() != 1 {
				t.Fatalf("v2 was evicted or overwritten by stale v1 query: v2Calls=%d", v2Calls.Load())
			}
		})
	}
}

func TestChannelsCacheSnapshotMismatchBindsToSnapshotVersion(t *testing.T) {
	var snapshotCalls atomic.Int32
	currentState := channelsState{key: "v1", visibleCount: 1, cacheable: true}

	reader := NewPublicReader(nil)
	reader.channelsStateHook = func(ctx context.Context) (channelsState, error) {
		return currentState, nil
	}
	reader.channelsSnapshotHook = func(ctx context.Context) (channelsState, []map[string]any, error) {
		n := snapshotCalls.Add(1)
		if n == 1 {
			// 预检看到 v1，但快照开启时已经提交了 v2。
			return channelsState{key: "v2", visibleCount: 1, cacheable: true}, sampleChannelRows("1", "v2数据", 7), nil
		}
		return currentState, sampleChannelRows("1", "v1数据", 8), nil
	}

	got, err := reader.Channels(t.Context())
	if err != nil {
		t.Fatalf("first call failed: %v", err)
	}
	if got[0]["page_count"] != 7 {
		t.Fatalf("expected snapshot v2 rows, got %#v", got)
	}

	// v2 结果不能挂到 v1 键下：再查 v1 必须未命中。
	gotV1, err := reader.Channels(t.Context())
	if err != nil {
		t.Fatalf("v1 call failed: %v", err)
	}
	if snapshotCalls.Load() != 2 || gotV1[0]["page_count"] != 8 {
		t.Fatalf("v2 result was wrongly cached under v1: calls=%d rows=%#v", snapshotCalls.Load(), gotV1)
	}

	// 查 v2 应该直接命中之前快照写入的缓存。
	currentState = channelsState{key: "v2", visibleCount: 1, cacheable: true}
	gotV2, err := reader.Channels(t.Context())
	if err != nil {
		t.Fatalf("v2 call failed: %v", err)
	}
	if snapshotCalls.Load() != 2 || gotV2[0]["page_count"] != 7 {
		t.Fatalf("expected v2 cache hit, calls=%d rows=%#v", snapshotCalls.Load(), gotV2)
	}
}

func TestChannelsCacheCallerCancellationSemantics(t *testing.T) {
	t.Run("one caller cancels while another waits", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var flightCanceled atomic.Bool
		state := channelsState{key: "v-shared", visibleCount: 1, cacheable: true}

		reader := NewPublicReader(nil)
		reader.channelsStateHook = func(ctx context.Context) (channelsState, error) {
			return state, nil
		}
		reader.channelsSnapshotHook = func(ctx context.Context) (channelsState, []map[string]any, error) {
			close(started)
			select {
			case <-ctx.Done():
				flightCanceled.Store(true)
				return channelsState{}, nil, ctx.Err()
			case <-release:
				return state, sampleChannelRows("1", "共享结果", 3), nil
			}
		}

		ctx1, cancel1 := context.WithCancel(t.Context())
		err1Ch := make(chan error, 1)
		go func() {
			_, err := reader.Channels(ctx1)
			err1Ch <- err
		}()
		<-started

		res2Ch := make(chan []map[string]any, 1)
		err2Ch := make(chan error, 1)
		go func() {
			rows, err := reader.Channels(t.Context())
			res2Ch <- rows
			err2Ch <- err
		}()
		time.Sleep(25 * time.Millisecond)

		// 取消调用方 1，不应中断仍在为调用方 2 执行的共享查询。
		cancel1()
		if err := <-err1Ch; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 1 error = %v, want context.Canceled", err)
		}
		time.Sleep(20 * time.Millisecond)
		if flightCanceled.Load() {
			t.Fatal("shared flight was canceled even though caller 2 was still waiting")
		}

		close(release)
		if err := <-err2Ch; err != nil {
			t.Fatalf("caller 2 failed: %v", err)
		}
		rows2 := <-res2Ch
		if len(rows2) != 1 || rows2[0]["page_count"] != 3 {
			t.Fatalf("unexpected caller 2 rows: %#v", rows2)
		}
	})

	t.Run("all callers cancel aborts flight and does not cache error", func(t *testing.T) {
		started := make(chan struct{})
		flightDone := make(chan error, 1)
		var calls atomic.Int32
		state := channelsState{key: "v-abort", visibleCount: 1, cacheable: true}

		reader := NewPublicReader(nil)
		reader.channelsStateHook = func(ctx context.Context) (channelsState, error) {
			return state, nil
		}
		reader.channelsSnapshotHook = func(ctx context.Context) (channelsState, []map[string]any, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-ctx.Done()
				flightDone <- ctx.Err()
				return channelsState{}, nil, ctx.Err()
			}
			return state, sampleChannelRows("1", "恢复成功", 4), nil
		}

		ctx1, cancel1 := context.WithCancel(t.Context())
		err1Ch := make(chan error, 1)
		go func() {
			_, err := reader.Channels(ctx1)
			err1Ch <- err
		}()
		<-started
		cancel1()
		if err := <-err1Ch; !errors.Is(err, context.Canceled) {
			t.Fatalf("sole caller error = %v, want context.Canceled", err)
		}
		select {
		case fErr := <-flightDone:
			if !errors.Is(fErr, context.Canceled) {
				t.Fatalf("flight error = %v, want context.Canceled", fErr)
			}
		case <-time.After(time.Second):
			t.Fatal("orphaned flight was not canceled after last waiter left")
		}

		// 下一个调用方必须能够重新发起查询并成功。
		rows, err := reader.Channels(t.Context())
		if err != nil {
			t.Fatalf("retry after cancellation failed: %v", err)
		}
		if len(rows) != 1 || rows[0]["page_count"] != 4 || calls.Load() != 2 {
			t.Fatalf("unexpected retry state: rows=%#v calls=%d", rows, calls.Load())
		}
	})
}

func TestChannelsCacheFailuresNotCachedAndNoStaleFallback(t *testing.T) {
	var failState, failSnapshot atomic.Bool
	var snapshotCalls atomic.Int32
	state := channelsState{key: "v1", visibleCount: 1, cacheable: true}

	reader := NewPublicReader(nil)
	reader.channelsStateHook = func(ctx context.Context) (channelsState, error) {
		if failState.Load() {
			return channelsState{}, errors.New("mysql unavailable")
		}
		return state, nil
	}
	reader.channelsSnapshotHook = func(ctx context.Context) (channelsState, []map[string]any, error) {
		snapshotCalls.Add(1)
		if failSnapshot.Load() {
			return channelsState{}, nil, errors.New("snapshot failed")
		}
		return state, sampleChannelRows("1", "正常", 2), nil
	}

	// 预热缓存。
	if _, err := reader.Channels(t.Context()); err != nil {
		t.Fatalf("warmup failed: %v", err)
	}

	// 状态读取失败时不得返回旧缓存。
	failState.Store(true)
	if rows, err := reader.Channels(t.Context()); err == nil || rows != nil {
		t.Fatalf("expected error on state failure, got rows=%#v err=%v", rows, err)
	}
	failState.Store(false)

	// 快照失败不得被缓存。
	state = channelsState{key: "v2", visibleCount: 1, cacheable: true}
	failSnapshot.Store(true)
	if _, err := reader.Channels(t.Context()); err == nil {
		t.Fatal("expected snapshot error")
	}
	failSnapshot.Store(false)
	rows, err := reader.Channels(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected recovery after snapshot error, got rows=%#v err=%v", rows, err)
	}
	if snapshotCalls.Load() != 3 {
		t.Fatalf("snapshotCalls = %d, want 3", snapshotCalls.Load())
	}
}

func TestChannelsCacheBoundedEviction(t *testing.T) {
	const maxEntries = 3
	reader := NewPublicReader(nil)
	reader.channelsCache = newChannelsCache(maxEntries, time.Second)

	curKey := ""
	reader.channelsStateHook = func(ctx context.Context) (channelsState, error) {
		return channelsState{key: curKey, visibleCount: 1, cacheable: true}, nil
	}
	reader.channelsSnapshotHook = func(ctx context.Context) (channelsState, []map[string]any, error) {
		return channelsState{key: curKey, visibleCount: 1, cacheable: true}, sampleChannelRows(curKey, "ch-"+curKey, 1), nil
	}

	for i := range 10 {
		curKey = fmt.Sprintf("v%d", i)
		if _, err := reader.Channels(t.Context()); err != nil {
			t.Fatalf("version %s failed: %v", curKey, err)
		}
		if reader.channelsCache.len() > maxEntries {
			t.Fatalf("cache size %d exceeded bound %d", reader.channelsCache.len(), maxEntries)
		}
	}
}

func TestChannelsQueryUsesCoveringIndexAndSchemaDefinesIt(t *testing.T) {
	if !strings.Contains(channelsJoinSQL, "FORCE INDEX (wiki_revision_visibility)") {
		t.Fatalf("channelsJoinSQL must hint wiki_revision_visibility: %s", channelsJoinSQL)
	}
	if strings.Contains(pageJoinSQL, "wiki_revision_visibility") {
		t.Fatalf("pageJoinSQL must remain unhinted for wide-column readers: %s", pageJoinSQL)
	}
	foundSchema := false
	for _, stmt := range SchemaStatements {
		if strings.Contains(stmt, "wiki_page_revisions") &&
			strings.Contains(stmt, "INDEX wiki_revision_visibility(id,channel_id,approved,rejected)") {
			foundSchema = true
			break
		}
	}
	if !foundSchema {
		t.Fatal("SchemaStatements missing wiki_revision_visibility covering index")
	}
	foundAlter := false
	for _, stmt := range AdditiveAlterStatements {
		if strings.Contains(stmt, "wiki_page_revisions") &&
			strings.Contains(stmt, "ADD INDEX wiki_revision_visibility(id,channel_id,approved,rejected)") &&
			strings.Contains(stmt, "ALGORITHM=INPLACE") &&
			strings.Contains(stmt, "LOCK=NONE") {
			foundAlter = true
			break
		}
	}
	if !foundAlter {
		t.Fatal("AdditiveAlterStatements missing online DDL for wiki_revision_visibility")
	}
}
