// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

import (
	"bytes"
	"errors"
	"github.com/minio/minio-go/v7"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestMinIOObjectStorage(t *testing.T) {
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("S3_TEST_ENDPOINT is not configured")
	}
	opt := S3Options{Endpoint: endpoint, Bucket: os.Getenv("S3_TEST_BUCKET"), Region: "us-east-1", AccessKey: os.Getenv("S3_TEST_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_TEST_SECRET_ACCESS_KEY")}
	s, err := NewS3(opt)
	if err != nil {
		t.Fatal(err)
	}
	a := tenant.WithContext(t.Context(), tenant.Context{TenantID: database.NewUUIDv7Hex()})
	b := tenant.WithContext(t.Context(), tenant.Context{TenantID: database.NewUUIDv7Hex()})
	payload := []byte("isolated synthetic media test")
	if _, err := s.Put(a, "community-media", "fixture", []byte("earlier synthetic version"), "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	meta, err := s.Put(a, "community-media", "fixture", payload, "application/octet-stream")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Delete(a, "community-media", "fixture")
	if got, err := s.Get(a, "community-media", "fixture"); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("signed read: %v", err)
	}
	if got, err := s.Exists(a, "community-media", "fixture"); err != nil || !got {
		t.Fatalf("existence %v %v", got, err)
	}
	if _, err := s.Get(b, "community-media", "fixture"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("foreign namespace read: %v", err)
	}
	u, _ := url.Parse(strings.TrimRight(endpoint, "/") + "/" + opt.Bucket + "/" + meta.Key)
	guest := &http.Client{Timeout: 5 * time.Second}
	resp, err := guest.Get(u.String())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 && resp.StatusCode != 404 {
		t.Fatalf("test bucket must be private, anonymous HTTP status %d", resp.StatusCode)
	}
	if err := s.Delete(a, "community-media", "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(a, "community-media", "fixture"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(a, "community-media", "fixture"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("deleted object: %v", err)
	}
	versioning, err := s.client.GetBucketVersioning(t.Context(), opt.Bucket)
	if err != nil {
		t.Fatal(err)
	}
	if versioning.Status == minio.Enabled || versioning.Status == minio.Suspended {
		for v := range s.client.ListObjects(t.Context(), opt.Bucket, minio.ListObjectsOptions{Prefix: meta.Key, WithVersions: true, Recursive: true}) {
			if v.Err != nil {
				t.Fatal(v.Err)
			}
			if v.Key == meta.Key {
				t.Fatal("a previous private object version or delete marker was retained")
			}
		}
	}
}
