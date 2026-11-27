package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const imageCacheAge = 24 * time.Hour
const imageCacheBatch = 128

var errImageSourceChanged = errors.New("image_source_changed")

func (p *ImagePipeline) fetchImageBytes(ctx context.Context, job db.MessageImageJob) ([]byte, string, error) {
	p.mu.Lock()
	fetcher := p.fetcher
	p.mu.Unlock()
	if fetcher == nil {
		return nil, "", fmt.Errorf("media_fetcher_unavailable")
	}
	remote, err := fetcher.FetchMessageImage(ctx, job.ChannelID, job.MessageID)
	if err != nil {
		return nil, "", err
	}
	if remote == nil || remote.MediaID != job.MediaID {
		return nil, "", errImageSourceChanged
	}
	if remote.FileSize > PipelineMaxImageBytes {
		return nil, "", fmt.Errorf("image_size_limit")
	}
	data, err := fetcher.DownloadRawMedia(ctx, remote.RawMedia, PipelineMaxImageBytes)
	if err != nil {
		return nil, "", err
	}
	mime, err := ValidateImageBytes(data, PipelineMaxImageBytes)
	if err != nil {
		return nil, "", fmt.Errorf("unsupported_image_type")
	}
	return data, mime, nil
}

type detachedImageCacheRepo interface {
	ListDetachedImageCache(ctx context.Context, tenantID, after string, cutoff time.Time, limit int) ([]db.ImageCacheEntry, error)
	EvictDetachedImageCache(ctx context.Context, tenantID string, entry db.ImageCacheEntry, cutoff time.Time, remove func() error) (bool, error)
}

func (p *ImagePipeline) reclaimImageCache(ctx context.Context) {
	tick := time.NewTimer(time.Minute)
	defer tick.Stop()
	cursor := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		batch, cancel := context.WithTimeout(ctx, 30*time.Second)
		next, count, size, err := p.reclaimImageCacheBatch(batch, cursor, time.Now().Add(-imageCacheAge))
		cancel()
		cursor = next
		if err != nil && ctx.Err() == nil {
			p.logger.Warn("回收已脱离引用的图片缓存失败", "error", err)
		}
		if count > 0 {
			p.logger.Info("已回收脱离引用的图片缓存", "files", count, "bytes", size)
		}
		tick.Reset(15 * time.Minute)
	}
}

func (p *ImagePipeline) reclaimImageCacheBatch(ctx context.Context, after string, cutoff time.Time) (string, int, int64, error) {
	repo, ok := p.store.(detachedImageCacheRepo)
	if !ok {
		return "", 0, 0, nil
	}
	const owner = tenant.DefaultTenantID
	entries, err := repo.ListDetachedImageCache(ctx, owner, after, cutoff, imageCacheBatch)
	if err != nil {
		return after, 0, 0, err
	}
	root, err := os.OpenRoot(p.root)
	if err != nil {
		return after, 0, 0, err
	}
	defer root.Close()
	rootPath, err := filepath.Abs(p.root)
	if err != nil {
		return after, 0, 0, err
	}
	var reclaimed error
	var count int
	var size int64
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return after, count, size, err
		}
		after = entry.Digest
		if !validImageDigest(entry.Digest) {
			continue
		}
		path, err := filepath.Abs(entry.Path)
		if err != nil {
			continue
		}
		relative := filepath.Join(entry.Digest[:2], entry.Digest)
		if path != filepath.Join(rootPath, relative) {
			continue
		}
		lock := p.hashMutex(entry.Digest)
		if !lock.TryLock() {
			continue
		}
		var removed int64
		_, err = repo.EvictDetachedImageCache(ctx, owner, entry, cutoff, func() error {
			info, err := root.Lstat(relative)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
				return errImageCacheFileActive
			}
			if err := root.Remove(relative); err != nil {
				return err
			}
			removed = info.Size()
			return nil
		})
		lock.Unlock()
		if removed > 0 {
			count++
			size += removed
		}
		if err != nil && !errors.Is(err, errImageCacheFileActive) && reclaimed == nil {
			reclaimed = err
		}
	}
	if len(entries) < imageCacheBatch {
		after = ""
	}
	return after, count, size, reclaimed
}

var errImageCacheFileActive = errors.New("image cache file is active")

func validImageDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for _, c := range digest {
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (p *ImagePipeline) readCachedImage(asset *db.ImageAsset) ([]byte, error) {
	if asset.StoragePath == "" {
		return nil, os.ErrNotExist
	}
	r, err := os.OpenRoot(p.root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	rootPath, err := filepath.Abs(p.root)
	if err != nil {
		return nil, err
	}
	path, err := filepath.Abs(asset.StoragePath)
	if err != nil {
		return nil, fmt.Errorf("invalid_image_path")
	}
	rel, err := filepath.Rel(rootPath, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("invalid_image_path")
	}
	file, err := r.Open(rel)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, PipelineMaxImageBytes+1))
}

// The recognizer holds the digest lock. After eviction a live message can
// restore this exact image, including when retry reuses the recorded digest.
func (p *ImagePipeline) recognitionImageBytes(ctx context.Context, asset *db.ImageAsset, job db.MessageImageJob) ([]byte, error) {
	data, err := p.readCachedImage(asset)
	if !errors.Is(err, os.ErrNotExist) {
		return data, err
	}
	data, mime, err := p.fetchImageBytes(ctx, job)
	if err != nil {
		return nil, err
	}
	if imageDigest(data) != asset.SHA256 {
		return nil, fmt.Errorf("image_content_changed")
	}
	asset.MimeType = mime
	if err := p.persistAsset(ctx, asset.SHA256, data, mime); err != nil {
		return nil, err
	}
	return data, nil
}
