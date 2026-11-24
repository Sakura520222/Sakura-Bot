// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/Sakura520222/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package storage 提供统一的多租户对象存储抽象（RFC §3.1 / §4.2）：
// 所有对象路径强制归一化至 tenants/{tenant_id}/{module}/{object_id} 前缀，
// 防止跨租户路径越权与目录穿越；自部署默认使用 LocalFSStorage，SaaS 可平滑替换 S3/MinIO。
package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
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
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, `/\`) || !validSegmentRE.MatchString(s) {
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
	abs, err := filepath.Abs(strings.TrimSpace(rootDir))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return nil, err
	}
	return &LocalFSStorage{rootDir: abs}, nil
}

func (l *LocalFSStorage) resolvePath(ctx context.Context, module, objectID string) (string, string, error) {
	key, err := BuildTenantObjectKey(ctx, module, objectID)
	if err != nil {
		return "", "", err
	}
	full := filepath.Join(l.rootDir, filepath.FromSlash(key))
	rel, err := filepath.Rel(l.rootDir, full)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", "", ErrInvalidObjectPath
	}
	return key, full, nil
}

// Put 原子写入租户隔离对象并返回校验和元数据。
func (l *LocalFSStorage) Put(ctx context.Context, module, objectID string, data []byte, contentType string) (*ObjectMeta, error) {
	key, full, err := l.resolvePath(ctx, module, objectID)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}

	tmp, err := os.CreateTemp(dir, ".obj-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpPath, full); err != nil {
		return nil, err
	}
	cleanup = false

	sum := sha256.Sum256(data)
	return &ObjectMeta{
		Key:         key,
		SizeBytes:   int64(len(data)),
		ContentType: contentType,
		SHA256:      hex.EncodeToString(sum[:]),
	}, nil
}

// Get 读取当前租户作用域下的对象内容。
func (l *LocalFSStorage) Get(ctx context.Context, module, objectID string) ([]byte, error) {
	_, full, err := l.resolvePath(ctx, module, objectID)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(full)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrObjectNotFound
		}
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// Delete 删除当前租户作用域下的对象（幂等）。
func (l *LocalFSStorage) Delete(ctx context.Context, module, objectID string) error {
	_, full, err := l.resolvePath(ctx, module, objectID)
	if err != nil {
		return err
	}
	err = os.Remove(full)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Exists 检查对象是否存在于当前租户前缀下。
func (l *LocalFSStorage) Exists(ctx context.Context, module, objectID string) (bool, error) {
	_, full, err := l.resolvePath(ctx, module, objectID)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return info.Mode().IsRegular(), nil
}
