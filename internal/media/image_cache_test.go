package media

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type imageCacheTestRepo struct {
	ImageRepo
	candidates []db.ImageCacheEntry
	active     string
	evicted    map[string]bool
	written    []db.ImageAsset
}

func (r *imageCacheTestRepo) ListDetachedImageCache(_ context.Context, owner, _ string, _ time.Time, _ int) ([]db.ImageCacheEntry, error) {
	if owner != tenant.DefaultTenantID {
		return nil, errors.New("unexpected cache owner")
	}
	return r.candidates, nil
}

func (r *imageCacheTestRepo) EvictDetachedImageCache(_ context.Context, _ string, entry db.ImageCacheEntry, _ time.Time, remove func() error) (bool, error) {
	if entry.Digest == r.active {
		return false, nil
	}
	if err := remove(); err != nil {
		return false, err
	}
	r.evicted[entry.Digest] = true
	return true, nil
}

func (r *imageCacheTestRepo) UpsertAsset(_ context.Context, asset db.ImageAsset) error {
	r.written = append(r.written, asset)
	return nil
}

func TestReclaimDetachedCacheChecksFileAndReference(t *testing.T) {
	root := t.TempDir()
	cutoff := time.Now().Add(-imageCacheAge)
	seed := func(dir, stem string, when time.Time) db.ImageCacheEntry {
		t.Helper()
		digest := strings.Repeat(stem, 64)
		folder := filepath.Join(dir, digest[:2])
		if err := os.MkdirAll(folder, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(folder, digest)
		if err := os.WriteFile(path, []byte("cache"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
		return db.ImageCacheEntry{Digest: digest, Path: path}
	}
	older := cutoff.Add(-time.Hour)
	detached := seed(root, "a", older)
	active := seed(root, "b", older)
	recent := seed(root, "c", time.Now())
	outside := seed(t.TempDir(), "d", older)
	busy := seed(root, "e", older)
	repo := &imageCacheTestRepo{candidates: []db.ImageCacheEntry{detached, active, recent, outside, busy},
		active: active.Digest, evicted: make(map[string]bool)}
	p := NewImagePipeline(PipelineOptions{Store: repo, RootDir: root})
	lock := p.hashMutex(busy.Digest)
	lock.Lock()
	_, count, size, err := p.reclaimImageCacheBatch(t.Context(), "", cutoff)
	lock.Unlock()
	if err != nil || count != 1 || size != 5 || len(repo.evicted) != 1 || !repo.evicted[detached.Digest] {
		t.Fatalf("unexpected release: %d files, %d bytes, %v, %v", count, size, repo.evicted, err)
	}
	if _, err := os.Stat(detached.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("detached cache still exists: %v", err)
	}
	for _, item := range []db.ImageCacheEntry{active, recent, outside, busy} {
		if content, err := os.ReadFile(item.Path); err != nil || string(content) != "cache" {
			t.Fatalf("protected cache changed: %v", err)
		}
	}
}

type imageCacheTestFetcher struct {
	data       []byte
	mediaID    string
	fileSource string
}

func (f *imageCacheTestFetcher) FetchMessageImage(_ context.Context, channelID string, messageID int64) (*RemoteImageMessage, error) {
	if channelID != f.fileSource || messageID != 1 {
		return nil, errors.New("wrong source message")
	}
	return &RemoteImageMessage{MediaID: f.mediaID, FileSize: int64(len(f.data))}, nil
}

func (f *imageCacheTestFetcher) DownloadRawMedia(_ context.Context, _ any, limit int64) ([]byte, error) {
	if int64(len(f.data)) > limit {
		return nil, errors.New("fixture exceeds download limit")
	}
	return f.data, nil
}

func TestRestoreEvictedImageVerifiesSourceAndDigest(t *testing.T) {
	data := makeTinyPNG(t, color.RGBA{R: 100, A: 255})
	other := makeTinyPNG(t, color.RGBA{B: 100, A: 255})
	repo := &imageCacheTestRepo{}
	root := t.TempDir()
	p := NewImagePipeline(PipelineOptions{Store: repo, RootDir: root})
	fetcher := &imageCacheTestFetcher{data: data, mediaID: "photo:one", fileSource: "42"}
	p.fetcher = fetcher
	job := db.MessageImageJob{ChannelID: "42", MessageID: 1, MediaID: fetcher.mediaID}
	digest := imageDigest(data)
	for _, stale := range []struct {
		id   string
		data []byte
	}{
		{"photo:changed", data}, {job.MediaID, other},
	} {
		fetcher.mediaID, fetcher.data = stale.id, stale.data
		if _, err := p.recognitionImageBytes(t.Context(), &db.ImageAsset{SHA256: digest}, job); err == nil || len(repo.written) != 0 {
			t.Fatalf("changed media reached the cache: %v", err)
		}
	}
	fetcher.mediaID, fetcher.data = job.MediaID, data
	path := filepath.Join(root, digest[:2], digest)
	asset := &db.ImageAsset{SHA256: digest, StoragePath: path}
	got, err := p.recognitionImageBytes(t.Context(), asset, job)
	if err != nil || !bytes.Equal(got, data) || len(repo.written) != 1 || repo.written[0].StoragePath != path {
		t.Fatalf("valid message could not restore the cached bytes: %v", err)
	}
	fetcher.mediaID = "photo:changed"
	if got, err := p.recognitionImageBytes(t.Context(), asset, job); err != nil || !bytes.Equal(got, data) || len(repo.written) != 1 {
		t.Fatalf("existing bytes did not serve from the cache: %v", err)
	}
}
