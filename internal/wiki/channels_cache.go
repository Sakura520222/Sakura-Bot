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
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

const (
	defaultChannelsCacheMaxEntries = 16
	defaultChannelsFlightTimeout   = 30 * time.Second
	maxCacheableVisibleChannels    = 500
)

type channelsState struct {
	key          string
	visibleCount int
	cacheable    bool
}

type channelsCacheEntry struct {
	key       string
	rows      []map[string]any
	jsonBytes []byte
	etag      string
	seq       uint64
}

type channelsFlight struct {
	done      chan struct{}
	cancel    context.CancelFunc
	waiters   int
	startSeq  uint64
	entry     *channelsCacheEntry
	cacheable bool
	err       error
}

type channelsCache struct {
	mu            sync.Mutex
	maxEntries    int
	flightTimeout time.Duration
	entries       map[string]*list.Element
	order         *list.List
	inflight      map[string]*channelsFlight
	seq           uint64
}

func newChannelsCache(maxEntries int, flightTimeout time.Duration) *channelsCache {
	if maxEntries <= 0 {
		maxEntries = defaultChannelsCacheMaxEntries
	}
	if flightTimeout <= 0 {
		flightTimeout = defaultChannelsFlightTimeout
	}
	return &channelsCache{
		maxEntries:    maxEntries,
		flightTimeout: flightTimeout,
		entries:       make(map[string]*list.Element, maxEntries),
		order:         list.New(),
		inflight:      make(map[string]*channelsFlight),
	}
}

func (c *channelsCache) nextSeqLocked() uint64 {
	c.seq++
	return c.seq
}

func (c *channelsCache) get(key string) (*channelsCacheEntry, bool) {
	if c == nil || key == "" {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getLocked(key)
}

func (c *channelsCache) getLocked(key string) (*channelsCacheEntry, bool) {
	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*channelsCacheEntry), true
}

func (c *channelsCache) put(entry *channelsCacheEntry) {
	if c == nil || entry == nil || entry.key == "" {
		return
	}
	c.mu.Lock()
	startSeq := c.nextSeqLocked()
	c.putLocked(entry, startSeq)
	c.mu.Unlock()
}

func (c *channelsCache) putLocked(entry *channelsCacheEntry, startSeq uint64) {
	if c.maxEntries <= 0 || entry == nil || entry.key == "" {
		return
	}
	if elem, ok := c.entries[entry.key]; ok {
		existing := elem.Value.(*channelsCacheEntry)
		if existing.seq > startSeq {
			return
		}
		entry.seq = c.nextSeqLocked()
		elem.Value = entry
		c.order.MoveToFront(elem)
		return
	}
	if c.order.Len() >= c.maxEntries {
		tail := c.order.Back()
		if tail != nil {
			victim := tail.Value.(*channelsCacheEntry)
			// 缓存已满且最旧条目仍严格新于本次查询启动序号时，拒绝用旧查询结果挤出更新的版本。
			if victim.seq > startSeq {
				return
			}
			c.order.Remove(tail)
			delete(c.entries, victim.key)
		}
	}
	entry.seq = c.nextSeqLocked()
	elem := c.order.PushFront(entry)
	c.entries[entry.key] = elem
}

func (c *channelsCache) len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

type channelsSnapshotLoader func(ctx context.Context) (channelsState, []map[string]any, error)

// getOrLoad 在相同状态键下执行并发去重；单个调用方取消不会中断仍有其他调用方等待的共享查询。
func (c *channelsCache) getOrLoad(ctx context.Context, reqKey string, load channelsSnapshotLoader) (*channelsCacheEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	c.mu.Lock()
	if entry, ok := c.getLocked(reqKey); ok {
		c.mu.Unlock()
		return entry, nil
	}
	f, ok := c.inflight[reqKey]
	if ok {
		f.waiters++
	} else {
		startSeq := c.nextSeqLocked()
		flightCtx, flightCancel := context.WithTimeout(context.Background(), c.flightTimeout)
		f = &channelsFlight{
			done:     make(chan struct{}),
			cancel:   flightCancel,
			waiters:  1,
			startSeq: startSeq,
		}
		c.inflight[reqKey] = f
		go func() {
			defer func() {
				flightCancel()
				if r := recover(); r != nil {
					f.err = fmt.Errorf("wiki channels cache load panic: %v", r)
				}
				c.mu.Lock()
				if c.inflight[reqKey] == f {
					delete(c.inflight, reqKey)
				}
				if f.err == nil && f.entry != nil && f.cacheable {
					c.putLocked(f.entry, f.startSeq)
				}
				c.mu.Unlock()
				close(f.done)
			}()

			snapState, rows, err := load(flightCtx)
			if err != nil {
				f.err = err
				return
			}
			entry, encErr := encodeChannelsEntry(snapState.key, rows)
			if encErr != nil {
				f.err = encErr
				return
			}
			f.entry = entry
			f.cacheable = snapState.cacheable && snapState.key != ""
		}()
	}
	c.mu.Unlock()

	select {
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		return f.entry, nil
	case <-ctx.Done():
		c.mu.Lock()
		f.waiters--
		shouldCancel := f.waiters == 0
		if shouldCancel && c.inflight[reqKey] == f {
			delete(c.inflight, reqKey)
		}
		c.mu.Unlock()
		if shouldCancel {
			f.cancel()
		}
		return nil, ctx.Err()
	}
}

func encodeChannelsEntry(key string, rows []map[string]any) (*channelsCacheEntry, error) {
	cloned := cloneChannelRows(rows)
	raw, err := json.Marshal(cloned)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	etag := fmt.Sprintf(`W/"%s"`, hex.EncodeToString(sum[:]))
	return &channelsCacheEntry{
		key:       key,
		rows:      cloned,
		jsonBytes: raw,
		etag:      etag,
	}, nil
}

func cloneChannelRows(src []map[string]any) []map[string]any {
	if len(src) == 0 {
		return []map[string]any{}
	}
	out := make([]map[string]any, len(src))
	for i, row := range src {
		out[i] = cloneJSONMap(row)
	}
	return out
}

func cloneJSONMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneJSONValue(v)
	}
	return dst
}

func cloneJSONValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return cloneJSONMap(val)
	case []any:
		cp := make([]any, len(val))
		for i, item := range val {
			cp[i] = cloneJSONValue(item)
		}
		return cp
	case []string:
		return append([]string(nil), val...)
	case []byte:
		return bytes.Clone(val)
	default:
		return val
	}
}
