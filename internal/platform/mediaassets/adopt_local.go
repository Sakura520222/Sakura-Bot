package mediaassets

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// AdoptLocalMedia keeps object IDs and source files across an in-place move to S3.
// A verified destination copy can be reused after a crash before the SQL update.
func AdoptLocalMedia(ctx context.Context, cfg *config.Config, db *sql.DB) (int, error) {
	target, backend, err := storage.OpenConfigured(cfg)
	if err != nil {
		return 0, err
	}
	if target == nil || !strings.HasPrefix(backend, "s3-") {
		return 0, errors.New("an S3 destination is required")
	}
	root := strings.TrimSpace(cfg.Env.Get("OBJECT_STORAGE_LOCAL_PATH"))
	if root == "" {
		root = filepath.Join(cfg.DataDirectory(), "objects")
	}
	source, err := storage.NewLocalFSStorage(root)
	if err != nil {
		return 0, err
	}
	return copyLocalMedia(ctx, db, source, target, backend)
}

func copyLocalMedia(ctx context.Context, db *sql.DB, source, target storage.ObjectStorage, backend string) (int, error) {
	moved := 0
	cursor := ""
	for {
		//nolint:tenantsql // Operator migration reads the scoped metadata of local objects only.
		rows, err := db.QueryContext(ctx, "SELECT "+columns+" FROM media_objects WHERE backend='local' AND status='active' AND object_id>? ORDER BY object_id LIMIT 32", cursor)
		if err != nil {
			return moved, err
		}
		var batch []Asset
		for rows.Next() {
			a, err := assetRow(rows)
			if err != nil {
				rows.Close()
				return moved, err
			}
			batch = append(batch, a)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return moved, err
		}
		if len(batch) == 0 {
			return moved, nil
		}
		for _, a := range batch {
			objCtx := tenant.WithContext(ctx, tenant.Context{TenantID: a.tenantID, CommunityID: a.communityID})
			body, err := source.Get(objCtx, a.module, a.key)
			if err != nil {
				return moved, fmt.Errorf("read source object: %w", err)
			}
			if int64(len(body)) != a.Size || Digest(body) != a.Digest {
				return moved, errors.New("source object does not match its recorded digest")
			}
			exists, err := target.Exists(objCtx, a.module, a.key)
			if err != nil {
				return moved, err
			}
			if !exists {
				if _, err := target.Put(objCtx, a.module, a.key, body, a.ContentType); err != nil {
					return moved, err
				}
			}
			copy, err := target.Get(objCtx, a.module, a.key)
			if err != nil {
				return moved, err
			}
			if int64(len(copy)) != a.Size || Digest(copy) != a.Digest {
				return moved, errors.New("destination object does not match its recorded digest")
			}
			result, err := db.ExecContext(ctx, "UPDATE media_objects SET backend=? WHERE tenant_id=? AND community_id=? AND module=? AND id=? AND object_id=? AND digest=? AND backend='local' AND status='active'", backend, a.tenantID, a.communityID, a.module, a.ID, a.key, a.Digest)
			if err != nil {
				return moved, err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return moved, err
			}
			moved += int(n)
			cursor = a.key
		}
	}
}
