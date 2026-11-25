// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package vectorstore

import (
	"context"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"net/http"
	"os"
	"regexp"
)

var collectionName = regexp.MustCompile(`^sakura_private_[0-9a-f]{32}_[1-9][0-9]{0,5}$`)
var partitionName = regexp.MustCompile(`^[0-9a-f]{64}$`)

type TenantEraser interface{ PurgeTenant(context.Context) error }

func (q *Qdrant) PurgeTenant(ctx context.Context) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if !validKey(tid) {
		return ErrInvalidInput
	}
	var list struct {
		Collections []struct {
			Name string `json:"name"`
		} `json:"collections"`
	}
	if err = q.call(ctx, http.MethodGet, "/collections", nil, &list); err != nil {
		return err
	}
	if list.Collections == nil {
		return errors.New("invalid Qdrant collection inventory")
	}
	filter := qdrantFilter{Must: []qdrantCondition{{Key: "tenant_id", Match: map[string]string{"value": tid}}}}
	for _, c := range list.Collections {
		if !collectionName.MatchString(c.Name) {
			continue
		}
		path := "/collections/" + c.Name + "/points"
		if err = q.mutate(ctx, http.MethodPost, path+"/delete?wait=true&ordering=strong", map[string]any{"filter": filter}); err != nil && !statusIs(err, 404) {
			return err
		}
		var result struct {
			Count *int64 `json:"count"`
		}
		err = q.call(ctx, http.MethodPost, path+"/count", map[string]any{"filter": filter, "exact": true}, &result)
		if statusIs(err, 404) {
			continue
		}
		if err != nil {
			return err
		}
		if result.Count == nil || *result.Count != 0 {
			return errors.New("Qdrant tenant purge has not converged")
		}
	}
	return nil
}

const ownerFile = ".tenant-owner-v1"

func markPartition(path, tid string) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	owner := hashKey("tenant-owner", tid)
	existing, err := root.ReadFile(ownerFile)
	if err == nil {
		if string(existing) != owner {
			return errors.New("private partition owner mismatch")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := root.OpenFile(ownerFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		data, e := root.ReadFile(ownerFile)
		if e != nil {
			return e
		}
		if string(data) != owner {
			return errors.New("private partition owner mismatch")
		}
		return nil
	}
	if err != nil {
		return err
	}
	_, werr := f.WriteString(owner)
	if werr == nil {
		werr = f.Sync()
	}
	return errors.Join(werr, f.Close())
}
func (l *Local) PurgeTenant(ctx context.Context) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if !validKey(tid) {
		return ErrInvalidInput
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	root, err := os.OpenRoot(l.root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	files, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	owner := hashKey("tenant-owner", tid)
	unattributed := false
	for _, f := range files {
		if err = ctx.Err(); err != nil {
			return err
		}
		name := f.Name()
		if !partitionName.MatchString(name) {
			continue
		}
		if !f.IsDir() || f.Type()&os.ModeSymlink != 0 {
			return ErrInvalidInput
		}
		sub, err := root.OpenRoot(name)
		if err != nil {
			return err
		}
		mark, err := sub.ReadFile(ownerFile)
		sub.Close()
		if errors.Is(err, os.ErrNotExist) {
			unattributed = true
			continue
		}
		if err != nil {
			return err
		}
		if !partitionName.MatchString(string(mark)) {
			return ErrInvalidInput
		}
		if string(mark) != owner {
			continue
		}
		if elem := l.byKey[name]; elem != nil {
			if elem.Value.(*localPartition).refs != 0 {
				return errors.New("private partition busy")
			}
			if err = l.evict(elem); err != nil {
				return err
			}
		}
		if err = root.RemoveAll(name); err != nil {
			return err
		}
	}
	if unattributed {
		return errors.New("legacy unlabelled vector partitions require attribution")
	}
	return nil
}
