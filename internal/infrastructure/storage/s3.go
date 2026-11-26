// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const (
	MaxObjectBytes          = 16 << 20
	MaxForwardingMediaBytes = 50 << 20
	ForwardingMediaModule   = "forwarding-media"
)

func objectLimit(module string) int {
	if module == ForwardingMediaModule {
		return MaxForwardingMediaBytes
	}
	return MaxObjectBytes
}

var ErrObjectTooLarge = errors.New("object exceeds storage size limit")

type S3Options struct{ Endpoint, Bucket, Region, AccessKey, SecretKey, SessionToken string }
type S3 struct {
	client *minio.Client
	bucket string
}

func NewS3(opt S3Options) (*S3, error) {
	u, err := url.Parse(opt.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || opt.Bucket == "" || strings.ContainsAny(opt.Bucket, "/\\") || opt.AccessKey == "" || opt.SecretKey == "" {
		return nil, errors.New("invalid S3 endpoint, bucket or credentials")
	}
	c, err := minio.New(u.Host, &minio.Options{Secure: u.Scheme == "https", Region: opt.Region, Creds: credentials.NewStaticV4(opt.AccessKey, opt.SecretKey, opt.SessionToken)})
	if err != nil {
		return nil, err
	}
	return &S3{client: c, bucket: opt.Bucket}, nil
}

func OpenConfigured(cfg *config.Config) (ObjectStorage, string, error) {
	if cfg == nil || cfg.Env == nil {
		return nil, "", errors.New("object storage configuration unavailable")
	}
	env := cfg.Env
	driver := strings.ToLower(strings.TrimSpace(env.Get("OBJECT_STORAGE_DRIVER")))
	if driver == "" {
		switch {
		case env.Get("S3_ENDPOINT") != "":
			driver = "s3"
		case cfg.IsSaaSMode():
			return nil, "", nil
		default:
			driver = "local"
		}
	}
	switch driver {
	case "local":
		if cfg.IsSaaSMode() {
			return nil, "", errors.New("SaaS media requires shared S3 storage")
		}
		root := strings.TrimSpace(env.Get("OBJECT_STORAGE_LOCAL_PATH"))
		if root == "" {
			root = filepath.Join(filepath.Dir(cfg.ConfigPath()), "objects")
		}
		l, err := NewLocalFSStorage(root)
		return l, "local", err
	case "s3":
		opt := S3Options{Endpoint: strings.TrimRight(env.Get("S3_ENDPOINT"), "/"), Bucket: env.Get("S3_BUCKET"), Region: env.Get("S3_REGION"), AccessKey: env.Get("S3_ACCESS_KEY_ID"), SecretKey: env.Get("S3_SECRET_ACCESS_KEY"), SessionToken: env.Get("S3_SESSION_TOKEN")}
		s, err := NewS3(opt)
		hash := sha256.Sum256([]byte(opt.Endpoint + "/" + opt.Bucket))
		return s, "s3-" + hex.EncodeToString(hash[:12]), err
	default:
		return nil, "", errors.New("unknown OBJECT_STORAGE_DRIVER")
	}
}

func (s *S3) Put(ctx context.Context, module, id string, data []byte, mime string) (*ObjectMeta, error) {
	key, err := BuildTenantObjectKey(ctx, module, id)
	if err != nil {
		return nil, err
	}
	if len(data) > objectLimit(module) {
		return nil, ErrObjectTooLarge
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err = s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{ContentType: mime, DisableMultipart: true})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	return &ObjectMeta{Key: key, SizeBytes: int64(len(data)), ContentType: mime, SHA256: hex.EncodeToString(sum[:])}, nil
}
func missingS3(err error) bool {
	return minio.ToErrorResponse(err).Code == "NoSuchKey" || minio.ToErrorResponse(err).Code == "NoSuchObject"
}
func (s *S3) Get(ctx context.Context, module, id string) ([]byte, error) {
	key, err := BuildTenantObjectKey(ctx, module, id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer obj.Close()
	data, err := boundedRead(obj, objectLimit(module))
	if missingS3(err) {
		return nil, ErrObjectNotFound
	}
	return data, err
}
func boundedRead(r io.Reader, limit int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if len(data) > limit {
		return nil, ErrObjectTooLarge
	}
	return data, err
}
func (s *S3) Delete(ctx context.Context, module, id string) error {
	key, err := BuildTenantObjectKey(ctx, module, id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	versioning, err := s.client.GetBucketVersioning(ctx, s.bucket)
	if err != nil {
		return err
	}
	if versioning.Status == minio.Enabled || versioning.Status == minio.Suspended {
		// A plain DELETE on versioned S3 creates a marker and leaves private bytes behind.
		for entry := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: key, WithVersions: true, Recursive: true}) {
			if entry.Err != nil {
				return entry.Err
			}
			if entry.Key != key {
				continue
			}
			version := entry.VersionID
			if version == "" {
				version = "null"
			}
			if err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{VersionID: version}); err != nil && !missingS3(err) {
				return err
			}
		}
		return ctx.Err()
	}
	err = s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
	if missingS3(err) {
		return nil
	}
	return err
}
func (s *S3) Exists(ctx context.Context, module, id string) (bool, error) {
	key, err := BuildTenantObjectKey(ctx, module, id)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err = s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if missingS3(err) {
		return false, nil
	}
	return err == nil, err
}

var _ ObjectStorage = (*S3)(nil)
