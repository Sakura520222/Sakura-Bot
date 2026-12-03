// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package storage

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/minio/minio-go/v7"
)

// TenantEraser is intentionally separate from single-object access. Callers
// derive the tenant from a fenced erasure job, never from an object key.
type TenantEraser interface {
	PurgeTenant(context.Context) (bool, error)
}
type ModuleEraser interface {
	PurgeModule(context.Context, string) (bool, error)
}

func (l *LocalFSStorage) PurgeModule(ctx context.Context, module string) (bool, error) {
	root, _, err := l.directory(ctx, module, "export-part", false)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()
	f, err := root.Open(".")
	if err != nil {
		return false, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return false, err
	}
	for _, e := range entries[:min(128, len(entries))] {
		if err = ctx.Err(); err != nil {
			return false, err
		}
		if err = root.RemoveAll(e.Name()); err != nil {
			return false, err
		}
	}
	return len(entries) <= 128, nil
}
func (s *S3) PurgeModule(ctx context.Context, module string) (bool, error) {
	key, err := BuildTenantObjectKey(ctx, module, "part")
	if err != nil {
		return false, err
	}
	prefix := strings.TrimSuffix(key, "part")
	return s.purgePrefix(ctx, prefix, prefix)
}

func (l *LocalFSStorage) PurgeTenant(ctx context.Context) (bool, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return false, err
	}
	if err = validateSegment(tid); err != nil {
		return false, err
	}
	if err = ctx.Err(); err != nil {
		return false, err
	}
	root, err := os.OpenRoot(l.rootDir)
	if err != nil {
		return false, err
	}
	defer root.Close()
	info, err := root.Lstat("tenants")
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, ErrInvalidObjectPath
	}
	parent, err := root.OpenRoot("tenants")
	if err != nil {
		return false, err
	}
	defer parent.Close()
	info, err = parent.Lstat(tid)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, ErrInvalidObjectPath
	}
	// os.Root confines traversal and RemoveAll unlinks nested symlinks without following them.
	if err = parent.RemoveAll(tid); err != nil {
		return false, err
	}
	return true, nil
}

func (s *S3) PurgeTenant(ctx context.Context) (bool, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return false, err
	}
	if err = validateSegment(tid); err != nil {
		return false, err
	}
	prefix := "tenants/" + tid + "/"
	// MinIO can require an exact object key when listing multipart uploads
	// with a non-empty prefix. Enumerate the bucket and only abort this tenant's uploads.
	return s.purgePrefix(ctx, prefix, "")
}
func (s *S3) purgePrefix(ctx context.Context, prefix, multipartPrefix string) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ver, err := s.client.GetBucketVersioning(ctx, s.bucket)
	if err != nil {
		return false, err
	}
	versioned := ver.Status == minio.Enabled || ver.Status == minio.Suspended
	n := 0
	for o := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true, WithVersions: versioned}) {
		if o.Err != nil {
			return false, o.Err
		}
		if !strings.HasPrefix(o.Key, prefix) {
			return false, ErrInvalidObjectPath
		}
		version := o.VersionID
		if versioned && version == "" {
			version = "null"
		}
		if err := s.client.RemoveObject(ctx, s.bucket, o.Key, minio.RemoveObjectOptions{VersionID: version}); err != nil && !missingS3(err) {
			return false, err
		}
		n++
		if n >= 128 {
			return false, nil
		}
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	core := minio.Core{Client: s.client}
	var keyMarker, uploadMarker string
	for {
		page, err := core.ListMultipartUploads(ctx, s.bucket, multipartPrefix, keyMarker, uploadMarker, "", 128)
		if err != nil {
			return false, err
		}
		for _, upload := range page.Uploads {
			if !strings.HasPrefix(upload.Key, prefix) {
				if multipartPrefix != "" {
					return false, ErrInvalidObjectPath
				}
				continue
			}
			if err := core.AbortMultipartUpload(ctx, s.bucket, upload.Key, upload.UploadID); err != nil && minio.ToErrorResponse(err).Code != "NoSuchUpload" {
				return false, err
			}
			n++
			if n >= 128 {
				return false, nil
			}
		}
		if !page.IsTruncated {
			// Perform an empty verification pass after any removals.
			return n == 0 && ctx.Err() == nil, ctx.Err()
		}
		if page.NextKeyMarker == keyMarker && page.NextUploadIDMarker == uploadMarker {
			return false, errors.New("S3 multipart inventory did not advance")
		}
		keyMarker, uploadMarker = page.NextKeyMarker, page.NextUploadIDMarker
	}
}
