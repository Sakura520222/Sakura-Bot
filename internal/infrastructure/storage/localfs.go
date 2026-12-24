// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package storage 提供统一的多租户对象存储抽象（RFC §3.1 / §4.2）：
// 所有对象路径强制归一化至 tenants/{tenant_id}/{module}/{object_id} 前缀，
// 防止跨租户路径越权与目录穿越；自部署默认使用 LocalFSStorage，SaaS 可平滑替换 S3/MinIO。
package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	// ErrObjectNotFound 对象在当前租户前缀下不存在。
	ErrObjectNotFound = errors.New("对象不存在")
	// ErrInvalidObjectPath 模块名或对象 ID 包含非法字符或目录穿越序列。
	ErrInvalidObjectPath = errors.New("非法的对象存储路径")

	validSegmentRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

// ObjectMeta 描述已存储对象的元信息。
type ObjectMeta struct {
	Key         string `json:"key"`
	SizeBytes   int64  `json:"size_bytes"`
	ContentType string `json:"content_type,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
}

// ObjectStorage 抽象租户隔离对象存储接口（LocalFS / S3 / MinIO）。
type ObjectStorage interface {
	Put(ctx context.Context, module, objectID string, data []byte, contentType string) (*ObjectMeta, error)
	Get(ctx context.Context, module, objectID string) ([]byte, error)
	Delete(ctx context.Context, module, objectID string) error
	Exists(ctx context.Context, module, objectID string) (bool, error)
}

// BuildTenantObjectKey 构造符合 RFC §4.2 规范的租户前缀对象 Key：tenants/{tenant_id}/{module}/{object_id}。
func BuildTenantObjectKey(ctx context.Context, module, objectID string) (string, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return "", err
	}
	if err := validateSegment(tid); err != nil {
		return "", fmt.Errorf("%w: tenant_id", err)
	}
	if err := validateSegment(module); err != nil {
		return "", fmt.Errorf("%w: module", err)
	}
	if err := validateSegment(objectID); err != nil {
		return "", fmt.Errorf("%w: object_id", err)
	}
	return path.Join("tenants", tid, module, objectID), nil
}

func validateSegment(seg string) error {
	s := strings.TrimSpace(seg)
	if s != seg || strings.HasSuffix(s, ".") || !filepath.IsLocal(s) || s == "" || s == "." || s == ".." || strings.ContainsAny(s, `/\`) || !validSegmentRE.MatchString(s) {
		return ErrInvalidObjectPath
	}
	return nil
}

// LocalFSStorage 是自部署 All-in-One 模式的本地文件系统对象存储驱动。
type LocalFSStorage struct {
	rootDir string
}

// NewLocalFSStorage 以指定根目录构造本地对象存储驱动。
func NewLocalFSStorage(rootDir string) (*LocalFSStorage, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, ErrInvalidObjectPath
	}
	abs, err := filepath.Abs(strings.TrimSpace(rootDir))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return nil, err
	}
	return &LocalFSStorage{rootDir: abs}, nil
}

// Each operation opens its tenant/module directory as a capability. A symlink
// planted inside a tenant prefix cannot redirect reads or temporary writes outside it.
func (l *LocalFSStorage) directory(ctx context.Context, module, id string, create bool) (*os.Root, string, error) {
	key, err := BuildTenantObjectKey(ctx, module, id)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(l.rootDir)
	if err != nil {
		return nil, "", err
	}
	parts := strings.Split(key, "/")
	for _, part := range parts[:len(parts)-1] {
		if create {
			if err := root.Mkdir(part, 0750); err != nil && !errors.Is(err, os.ErrExist) {
				root.Close()
				return nil, "", err
			}
		}
		info, err := root.Lstat(part)
		if err != nil {
			root.Close()
			return nil, "", err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			root.Close()
			return nil, "", ErrInvalidObjectPath
		}
		next, err := root.OpenRoot(part)
		root.Close()
		if err != nil {
			return nil, "", err
		}
		root = next
	}
	return root, key, nil
}

func (l *LocalFSStorage) Put(ctx context.Context, module, id string, data []byte, contentType string) (*ObjectMeta, error) {
	if len(data) > objectLimit(module) {
		return nil, ErrObjectTooLarge
	}
	dir, key, err := l.directory(ctx, module, id, true)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	tmp := ".upload-" + hex.EncodeToString(nonce[:])
	f, err := dir.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer dir.Remove(tmp)
	if _, err = f.Write(data); err != nil {
		f.Close()
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" {
		// Some Windows filesystems reject handle-relative rename. Keep the validated
		// directory open and verify its identity before the same-directory replacement.
		opened, e := dir.Stat(".")
		if e != nil {
			return nil, e
		}
		actual, e := os.Stat(dir.Name())
		if e != nil {
			return nil, e
		}
		if !os.SameFile(opened, actual) {
			return nil, ErrInvalidObjectPath
		}
		err = os.Rename(filepath.Join(dir.Name(), tmp), filepath.Join(dir.Name(), id))
	} else {
		err = dir.Rename(tmp, id)
	}
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	return &ObjectMeta{Key: key, SizeBytes: int64(len(data)), ContentType: contentType, SHA256: hex.EncodeToString(sum[:])}, nil
}
func (l *LocalFSStorage) Get(ctx context.Context, module, id string) ([]byte, error) {
	dir, _, err := l.directory(ctx, module, id, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrObjectNotFound
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	info, err := dir.Lstat(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrObjectNotFound
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrInvalidObjectPath
	}
	f, err := dir.Open(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrObjectNotFound
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return boundedRead(f, objectLimit(module))
}
func (l *LocalFSStorage) Delete(ctx context.Context, module, id string) error {
	dir, _, err := l.directory(ctx, module, id, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	err = dir.Remove(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
func (l *LocalFSStorage) Exists(ctx context.Context, module, id string) (bool, error) {
	dir, _, err := l.directory(ctx, module, id, false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer dir.Close()
	info, err := dir.Lstat(id)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}
