// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mediaassets

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const (
	CommunityMedia = "community-media"
	WikiCover      = "wiki-cover"
	WikiAvatar     = "wiki-avatar"
	MaxUploadBytes = 8 << 20
)

var (
	ErrNotFound    = errors.New("media object not found")
	ErrInvalid     = errors.New("invalid media content or metadata")
	ErrConflict    = errors.New("media ID already has different content or is being removed")
	ErrUnavailable = errors.New("media object is unavailable")
	idRE           = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

type Asset struct {
	ID                                                  string `json:"id"`
	Name                                                string `json:"name"`
	ContentType                                         string `json:"content_type"`
	Size                                                int64  `json:"size_bytes"`
	Digest                                              string `json:"sha256"`
	CreatedMS                                           int64  `json:"created_ms"`
	tenantID, communityID, module, key, backend, status string
}

type Store struct {
	db      *sql.DB
	dialect database.Dialect
	objects storage.ObjectStorage
	backend string
	bill    *billing.Service
}

func New(db *sql.DB, dialect database.Dialect, objects storage.ObjectStorage, backend string, bill *billing.Service) *Store {
	return &Store{db: db, dialect: dialect, objects: objects, backend: backend, bill: bill}
}
func Open(cfg *config.Config, db *database.PlatformDB, dialect database.Dialect) (*Store, error) {
	backend, id, err := storage.OpenConfigured(cfg)
	if err != nil {
		return nil, err
	}
	if backend == nil {
		mode := strings.TrimSpace(cfg.Env.Get("WIKI_MEDIA_MODE"))
		if mode != "" && mode != "mirror" {
			return nil, errors.New("Wiki cutover/restore requires configured object storage")
		}
		return nil, nil
	}
	var bill *billing.Service
	if cfg.IsSaaSMode() {
		bill = billing.NewService(db, dialect)
	}
	return New(db.Raw(), dialect, backend, id, bill), nil
}
func (s *Store) Backend() string { return s.backend }
func Digest(data []byte) string  { v := sha256.Sum256(data); return hex.EncodeToString(v[:]) }
func (s *Store) lock() string {
	if s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}
func privateType(data []byte) string {
	t := http.DetectContentType(data)
	switch t {
	case "application/ogg", "image/jpeg", "image/png", "image/webp", "image/gif", "audio/mpeg", "audio/wave", "audio/ogg", "video/mp4", "video/webm":
		return t
	}
	return ""
}

const columns = "id,name,content_type,size_bytes,digest,created_ms,tenant_id,community_id,module,object_id,backend,status"

type scanner interface{ Scan(...any) error }

func assetRow(row scanner) (Asset, error) {
	var a Asset
	err := row.Scan(&a.ID, &a.Name, &a.ContentType, &a.Size, &a.Digest, &a.CreatedMS, &a.tenantID, &a.communityID, &a.module, &a.key, &a.backend, &a.status)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}
func newAsset(tid, cid, module, id, name, mime string, data []byte, backend string) Asset {
	return Asset{ID: id, Name: name, ContentType: mime, Size: int64(len(data)), Digest: Digest(data), CreatedMS: time.Now().UnixMilli(), tenantID: tid, communityID: cid, module: module, key: database.NewUUIDv7Hex(), backend: backend, status: "staging"}
}
func insert(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, a Asset) error {
	_, err := db.ExecContext(ctx, `INSERT INTO media_objects(id,name,content_type,size_bytes,digest,created_ms,tenant_id,community_id,module,object_id,backend,status,due_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,'staging',?)`, a.ID, a.Name, a.ContentType, a.Size, a.Digest, a.CreatedMS, a.tenantID, a.communityID, a.module, a.key, a.backend, a.CreatedMS+time.Hour.Milliseconds())
	return err
}
func objectCtx(ctx context.Context, tid string) context.Context {
	return tenant.WithContext(ctx, tenant.Context{TenantID: tid})
}
func (s *Store) read(ctx context.Context, a Asset) ([]byte, error) {
	if a.backend != s.backend {
		return nil, ErrUnavailable
	}
	data, err := s.objects.Get(objectCtx(ctx, a.tenantID), a.module, a.key)
	if err != nil || int64(len(data)) != a.Size || Digest(data) != a.Digest {
		return nil, ErrUnavailable
	}
	return data, nil
}
func (s *Store) write(ctx context.Context, a Asset, data []byte) error {
	_, err := s.objects.Put(objectCtx(ctx, a.tenantID), a.module, a.key, data, a.ContentType)
	if err != nil {
		return ErrUnavailable
	}
	_, err = s.read(ctx, a)
	return err
}
func (s *Store) Upload(ctx context.Context, community, id, name string, data []byte) (Asset, error) {
	return s.UploadWithAuthorization(ctx, community, id, name, data, nil)
}

// UploadWithAuthorization rechecks a delegated editor inside the same
// admission transaction that reserves space and creates the staging record.
func (s *Store) UploadWithAuthorization(ctx context.Context, community, id, name string, data []byte, authorize func(*sql.Tx) error) (Asset, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return Asset{}, err
	}
	name = strings.TrimSpace(name)
	if !idRE.MatchString(id) || !idRE.MatchString(community) || name == "" || utf8.RuneCountInString(name) > 160 || strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 || len(data) == 0 || len(data) > MaxUploadBytes {
		return Asset{}, ErrInvalid
	}
	mime := privateType(data)
	if mime == "" {
		return Asset{}, ErrInvalid
	}
	a := newAsset(tc.TenantID, community, CommunityMedia, id, name, mime, data, s.backend)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Asset{}, err
	}
	defer tx.Rollback()
	// Lock the tenant before the first snapshot read so concurrent uploads cannot exceed the plan.
	var found string
	err = tx.QueryRowContext(ctx, `SELECT t.id FROM tenants t JOIN communities c ON c.tenant_id=t.id WHERE c.id=? AND c.tenant_id=? AND t.status='active'`+s.lock(), community, tc.TenantID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return Asset{}, ErrNotFound
	}
	if err != nil {
		return Asset{}, err
	}
	if authorize != nil {
		if err := authorize(tx); err != nil {
			return Asset{}, err
		}
	}
	prior, err := assetRow(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM media_objects WHERE tenant_id=? AND community_id=? AND module=? AND id=?"+s.lock(), tc.TenantID, community, CommunityMedia, id))
	switch {
	case err == nil:
		if prior.Digest != a.Digest || prior.Name != a.Name || prior.backend != s.backend || prior.status == "deleting" {
			return Asset{}, ErrConflict
		}
		a = prior
		if a.status == "active" {
			return a, nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE media_objects SET due_ms=?
			WHERE tenant_id=? AND community_id=? AND module=? AND id=? AND object_id=? AND status='staging'`,
			time.Now().Add(time.Hour).UnixMilli(), a.tenantID, a.communityID, a.module, a.ID, a.key); err != nil {
			return Asset{}, err
		}
	case errors.Is(err, ErrNotFound):
		if s.bill != nil {
			if err := s.bill.AdmitStorage(ctx, tx, a.Size); err != nil {
				return Asset{}, err
			}
		}
		if err := insert(ctx, tx, a); err != nil {
			// IDs are globally opaque: a collision in another scope never reveals its metadata.
			if strings.Contains(err.Error(), "Duplicate entry") || strings.Contains(err.Error(), "UNIQUE constraint") {
				return Asset{}, ErrConflict
			}
			return Asset{}, err
		}
	default:
		return Asset{}, err
	}
	if err := tx.Commit(); err != nil {
		return Asset{}, err
	}
	if err := s.write(ctx, a, data); err != nil {
		return Asset{}, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE media_objects SET status='active',due_ms=0 WHERE tenant_id=? AND community_id=? AND id=? AND object_id=? AND status='staging'`, tc.TenantID, community, id, a.key)
	if err != nil {
		return Asset{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return Asset{}, err
	} else if n != 1 {
		current, err := s.privateAsset(ctx, community, id)
		if err != nil || current.key != a.key {
			return Asset{}, ErrConflict
		}
	}
	return a, nil
}

func (s *Store) privateAsset(ctx context.Context, community, id string) (Asset, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return Asset{}, err
	}
	return assetRow(s.db.QueryRowContext(ctx, "SELECT "+columns+" FROM media_objects WHERE tenant_id=? AND community_id=? AND module=? AND id=? AND status='active'", tid, community, CommunityMedia, id))
}
func (s *Store) Download(ctx context.Context, community, id string) (Asset, []byte, error) {
	a, err := s.privateAsset(ctx, community, id)
	if err != nil {
		return Asset{}, nil, err
	}
	data, err := s.read(ctx, a)
	return a, data, err
}
func (s *Store) List(ctx context.Context, community, after string) ([]Asset, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	if after != "" && !idRE.MatchString(after) {
		return nil, ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+columns+" FROM media_objects WHERE tenant_id=? AND community_id=? AND module=? AND status='active' AND id>? ORDER BY id LIMIT 51", tid, community, CommunityMedia, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Asset{}
	for rows.Next() {
		a, err := assetRow(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, a)
	}
	return items, rows.Err()
}
func (s *Store) Remove(ctx context.Context, community, id string) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE media_objects SET due_ms=CASE WHEN status='staging' THEN due_ms ELSE ? END,status='deleting' WHERE tenant_id=? AND community_id=? AND id=? AND module=? AND status<>'deleting'`, time.Now().UnixMilli(), tid, community, id, CommunityMedia)
	return err
}

func wikiModule(m string) bool { return m == WikiCover || m == WikiAvatar }
func (s *Store) StageWiki(ctx context.Context, module, mime string, data []byte) (Asset, error) {
	if !wikiModule(module) || mime == "" || len(data) == 0 || len(data) > storage.MaxObjectBytes {
		return Asset{}, ErrInvalid
	}
	a := newAsset(tenant.DefaultTenantID, "", module, database.NewUUIDv7Hex(), "", mime, data, s.backend)
	if err := insert(ctx, s.db, a); err != nil {
		return Asset{}, err
	}
	if err := s.write(ctx, a, data); err != nil {
		return Asset{}, err
	}
	return a, nil
}
func (s *Store) PublishWiki(ctx context.Context, tx *sql.Tx, a Asset) error {
	res, err := tx.ExecContext(ctx, `UPDATE media_objects SET status='active',due_ms=0 WHERE tenant_id=? AND module=? AND id=? AND object_id=? AND status='staging'`, tenant.DefaultTenantID, a.module, a.ID, a.key)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrConflict
	}
	return nil
}
func (s *Store) ReadWiki(ctx context.Context, module, id string) ([]byte, error) {
	if !wikiModule(module) {
		return nil, ErrNotFound
	}
	a, err := assetRow(s.db.QueryRowContext(ctx, "SELECT "+columns+" FROM media_objects WHERE tenant_id=? AND module=? AND id=? AND status IN ('active','deleting')", tenant.DefaultTenantID, module, id))
	if err != nil {
		return nil, err
	}
	return s.read(ctx, a)
}
func (s *Store) RetireWiki(ctx context.Context, tx *sql.Tx, module, id string) error {
	if id == "" || !wikiModule(module) {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE media_objects SET status='deleting',due_ms=? WHERE tenant_id=? AND module=? AND id=?`, time.Now().Add(5*time.Minute).UnixMilli(), tenant.DefaultTenantID, module, id)
	return err
}

func (s *Store) Collect(ctx context.Context) error {
	now := time.Now().UnixMilli()
	//nolint:tenantsql // The lifecycle worker discovers orphaned or abandoned objects across tenants; deletion uses their recorded owner.
	_, err := s.db.ExecContext(ctx, `UPDATE media_objects SET status='deleting',due_ms=? WHERE backend=? AND
 ((status='staging' AND due_ms<=?) OR (module='community-media' AND status='active' AND NOT EXISTS(
   SELECT 1 FROM communities c WHERE c.id=media_objects.community_id AND c.tenant_id=media_objects.tenant_id))
  OR (module=? AND status='active' AND due_ms<=? AND NOT EXISTS(
   SELECT 1 FROM forward_message_mappings m WHERE m.tenant_id=media_objects.tenant_id AND m.community_id=media_objects.community_id AND m.media_asset=media_objects.id)))`,
		now, s.backend, now, storage.ForwardingMediaModule, now)
	if err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT tenant_id,id,object_id,module FROM media_objects WHERE backend=? AND status='deleting' AND due_ms<=? ORDER BY due_ms LIMIT 20`, s.backend, now)
	if err != nil {
		return err
	}
	type job struct{ tid, id, key, module string }
	var jobs []job
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.tid, &j.id, &j.key, &j.module); err != nil {
			rows.Close()
			return err
		}
		jobs = append(jobs, j)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	retrying := false
	for _, j := range jobs {
		if err := s.objects.Delete(objectCtx(ctx, j.tid), j.module, j.key); err != nil {
			retrying = true
			if _, err = s.db.ExecContext(ctx, `UPDATE media_objects SET due_ms=? WHERE tenant_id=? AND id=? AND object_id=? AND status='deleting'`, now+time.Minute.Milliseconds(), j.tid, j.id, j.key); err != nil {
				return err
			}
			continue
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM media_objects WHERE tenant_id=? AND id=? AND object_id=? AND status='deleting'`, j.tid, j.id, j.key); err != nil {
			return err
		}
	}
	if retrying {
		return ErrUnavailable
	}
	return nil
}

type WikiObjectRef struct {
	Key, Backend, Digest string
	Size                 int64
}

func (s *Store) ReadWikiObject(ctx context.Context, module string, ref WikiObjectRef) ([]byte, error) {
	if !wikiModule(module) || !idRE.MatchString(ref.Key) {
		return nil, ErrNotFound
	}
	return s.read(ctx, Asset{tenantID: tenant.DefaultTenantID, module: module, key: ref.Key, backend: ref.Backend, Digest: ref.Digest, Size: ref.Size})
}

func (s *Store) Run(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			if err := s.Collect(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("对象存储清理暂缓")
			}
			timer.Reset(30 * time.Second)
		}
	}
}
