package db

import (
	"context"
	"time"
)

// ImageCacheEntry identifies the downloaded bytes, independently of the saved recognition.
type ImageCacheEntry struct {
	Digest string
	Path   string
}

// The legacy pipeline owns the default tenant's cache. Other tenants' live
// references must also protect the bytes while legacy storage shares a digest.
const detachedImageCachePredicate = `a.tenant_id=? AND a.recognized=TRUE AND a.storage_path<>''
	AND (COALESCE(TRIM(a.ocr),'')<>'' OR COALESCE(TRIM(a.description),'')<>'')
	AND a.updated_at<? AND NOT EXISTS (
		SELECT 1 FROM message_images m WHERE m.sha256=a.sha256 AND m.deleted=FALSE)`

func (m *Manager) ListDetachedImageCache(ctx context.Context, tenantID, after string, cutoff time.Time, limit int) ([]ImageCacheEntry, error) {
	rows, err := m.DB.QueryContext(ctx, `SELECT a.sha256,a.storage_path FROM image_assets a
		WHERE `+detachedImageCachePredicate+` AND a.sha256>? ORDER BY a.sha256 LIMIT ?`,
		tenantID, MysqlDatetime6(cutoff.UTC()), after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []ImageCacheEntry
	for rows.Next() {
		var entry ImageCacheEntry
		if err := rows.Scan(&entry.Digest, &entry.Path); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// EvictDetachedImageCache rechecks the original asset and active references
// before removing the bytes. The caller serializes file access for this digest.
// Clearing the cache pointer leaves the recognition and message history intact.
func (m *Manager) EvictDetachedImageCache(ctx context.Context, tenantID string, entry ImageCacheEntry, cutoff time.Time, remove func() error) (bool, error) {
	tx, err := m.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE image_assets a SET a.storage_path='' WHERE `+
		detachedImageCachePredicate+` AND a.sha256=? AND a.storage_path=?`,
		tenantID, MysqlDatetime6(cutoff.UTC()), entry.Digest, entry.Path)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if err := remove(); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
