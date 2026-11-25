// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package vectorstore

import (
	"container/list"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/Sakura520222/Sakura-Bot/internal/vectors"
)

const (
	localPartitions     = 4
	localPartitionCache = 4 << 20
)

type localPartition struct {
	key   string
	store *vectors.Store
	refs  int
}

// Local uses one private SQLite file per scope. The cache is limited to four
// handles; operations lease a handle until they finish so eviction never
// closes an active transaction.
type Local struct {
	root   string
	slots  chan struct{}
	mu     sync.Mutex
	closed bool
	lru    *list.List
	byKey  map[string]*list.Element
}

func NewLocal(root string) *Local {
	return &Local{
		root: root, slots: make(chan struct{}, localPartitions),
		lru: list.New(), byKey: make(map[string]*list.Element),
	}
}

func (l *Local) acquire(ctx context.Context, scope Scope, create bool) (*localPartition, error) {
	select {
	case l.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	l.mu.Lock()
	partition, err := l.partition(scope, create)
	l.mu.Unlock()
	if partition == nil {
		<-l.slots
	}
	return partition, err
}

func (l *Local) partition(scope Scope, create bool) (*localPartition, error) {
	if l.closed {
		return nil, os.ErrClosed
	}
	key := scope.partitionKey()
	if elem, ok := l.byKey[key]; ok {
		entry := elem.Value.(*localPartition)
		entry.refs++
		l.lru.MoveToFront(elem)
		return entry, nil
	}
	path := filepath.Join(l.root, key)
	store := vectors.NewReadWriteWithCacheBudget(path, scope.model.Dimension, localPartitionCache)
	if !create {
		if _, err := os.Stat(store.DBPath()); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
	} else if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	if err := markPartition(path, scope.tenantID); err != nil {
		return nil, err
	}

	if l.lru.Len() == localPartitions {
		// The current request already owns a slot, so at least one
		// resident partition has no active lease.
		for elem := l.lru.Back(); elem != nil; elem = elem.Prev() {
			entry := elem.Value.(*localPartition)
			if entry.refs == 0 {
				if err := l.evict(elem); err != nil {
					return nil, err
				}
				break
			}
		}
	}
	entry := &localPartition{key: key, store: store, refs: 1}
	l.byKey[key] = l.lru.PushFront(entry)
	return entry, nil
}

func (l *Local) evict(elem *list.Element) error {
	entry := elem.Value.(*localPartition)
	delete(l.byKey, entry.key)
	l.lru.Remove(elem)
	return entry.store.Close()
}

func (l *Local) release(entry *localPartition) {
	l.mu.Lock()
	entry.refs--
	if l.closed && entry.refs == 0 {
		_ = l.evict(l.byKey[entry.key])
	}
	l.mu.Unlock()
	<-l.slots
}

func (l *Local) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	var errs []error
	for elem := l.lru.Back(); elem != nil; {
		prev := elem.Prev()
		if elem.Value.(*localPartition).refs == 0 {
			errs = append(errs, l.evict(elem))
		}
		elem = prev
	}
	return errors.Join(errs...)
}

func (l *Local) Upsert(ctx context.Context, scope Scope, points []Point) error {
	if err := validateUpsert(ctx, scope, points); err != nil {
		return err
	}
	entry, err := l.acquire(ctx, scope, true)
	if err != nil {
		return err
	}
	defer l.release(entry)
	rows := make([]vectors.WriteRow, len(points))
	for i, point := range points {
		rows[i] = vectors.WriteRow{ID: point.ID, Document: point.Text, Vector: normalizedVector(point.Vector)}
	}
	_, err = entry.store.UpsertMany(ctx, "messages", rows)
	return err
}

func (l *Local) Search(ctx context.Context, scope Scope, vector []float32, size int) ([]Result, error) {
	if err := validateSearch(ctx, scope, vector, size); err != nil {
		return nil, err
	}
	entry, err := l.acquire(ctx, scope, false)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return []Result{}, nil
	}
	defer l.release(entry)
	hits, err := entry.store.Search(ctx, normalizedVector(vector), vectors.Options{Collection: "messages", TopK: size})
	if err != nil {
		return nil, err
	}
	results := make([]Result, len(hits))
	for i, hit := range hits {
		results[i] = Result{ID: hit.DocID, Text: hit.Document, Score: hit.Similarity}
	}
	return results, nil
}

func (l *Local) Delete(ctx context.Context, scope Scope, ids []string) error {
	if err := validateDelete(ctx, scope, ids); err != nil {
		return err
	}
	entry, err := l.acquire(ctx, scope, false)
	if err != nil || entry == nil {
		return err
	}
	defer l.release(entry)
	_, err = entry.store.Delete(ctx, "messages", ids)
	return err
}

func (l *Local) ClearArchive(ctx context.Context, scope Scope) error {
	if err := scope.validate(ctx); err != nil {
		return err
	}
	if scope.archiveIndex == "" {
		return ErrInvalidInput
	}
	entry, err := l.acquire(ctx, scope, false)
	if err != nil || entry == nil {
		return err
	}
	defer l.release(entry)
	_, err = entry.store.ClearCollection(ctx, "messages")
	return err
}
