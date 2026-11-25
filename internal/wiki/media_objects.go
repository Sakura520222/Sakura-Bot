// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package wiki

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type mediaJob struct{ module, id string }
type wikiImage struct {
	version, mime string
	data          []byte
}
type wikiRef struct{ id, version string }

func (s *Store) UseMedia(objects *mediaassets.Store, mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "mirror"
	}
	switch mode {
	case "mirror", "object", "restore":
	default:
		return errors.New("WIKI_MEDIA_MODE must be mirror, object or restore")
	}
	if objects == nil && mode != "mirror" {
		return errors.New("Wiki object migration requires the configured object store")
	}
	s.objects = objects
	s.mediaMode = mode
	if objects != nil {
		s.mediaJobs = make(chan mediaJob, 32)
		s.mediaPending = make(map[mediaJob]time.Time)
	}
	return nil
}
func (s *Store) notifyMedia(module, id string) {
	if s == nil || s.objects == nil {
		return
	}
	job := mediaJob{module, id}
	now := time.Now()
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()
	if until, ok := s.mediaPending[job]; ok && now.Before(until) {
		return
	}
	if len(s.mediaPending) >= 128 {
		for key, until := range s.mediaPending {
			if !now.Before(until) {
				delete(s.mediaPending, key)
			}
		}
	}
	if len(s.mediaPending) >= 128 {
		return
	}
	select {
	case s.mediaJobs <- job:
		s.mediaPending[job] = now.Add(time.Minute)
	default:
	}

}

func (s *Store) loadWikiImage(ctx context.Context, tx *sql.Tx, job mediaJob, lock bool) (wikiImage, error) {
	var img wikiImage
	q := "SELECT digest, image FROM wiki_channel_covers WHERE channel_id=?"
	if job.module == mediaassets.WikiAvatar {
		q = "SELECT CAST(profile_at AS CHAR), avatar_type, avatar FROM wiki_users WHERE id=? AND avatar IS NOT NULL"
	}
	if lock {
		q += " FOR UPDATE"
	}
	row := tx.QueryRowContext(ctx, q, job.id)
	var err error
	if job.module == mediaassets.WikiAvatar {
		var mime sql.NullString
		err = row.Scan(&img.version, &mime, &img.data)
		img.mime = mime.String
	} else {
		err = row.Scan(&img.version, &img.data)
		img.mime = SniffMediaType(img.data)
	}
	return img, err
}
func (s *Store) wikiRef(ctx context.Context, tx *sql.Tx, j mediaJob, lock bool) (wikiRef, error) {
	q := `SELECT asset_id,source_version FROM wiki_media_refs WHERE tenant_id=? AND module=? AND source_id=?`
	if lock {
		q += " FOR UPDATE"
	}
	var r wikiRef
	err := tx.QueryRowContext(ctx, q, tenant.DefaultTenantID, j.module, j.id).Scan(&r.id, &r.version)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return r, err
}
func (s *Store) cleanWikiRef(ctx context.Context, tx *sql.Tx, j mediaJob, r wikiRef) error {
	if r.id == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM wiki_media_refs WHERE tenant_id=? AND module=? AND source_id=? AND asset_id=?`, tenant.DefaultTenantID, j.module, j.id, r.id); err != nil {
		return err
	}
	return s.objects.RetireWiki(ctx, tx, j.module, r.id)
}
func (s *Store) setImageBytes(ctx context.Context, tx *sql.Tx, j mediaJob, b []byte) error {
	q := "UPDATE wiki_channel_covers SET image=? WHERE channel_id=?"
	if j.module == mediaassets.WikiAvatar {
		q = "UPDATE wiki_users SET avatar=? WHERE id=?"
	}
	_, err := tx.ExecContext(ctx, q, b, j.id)
	return err
}

// syncImage publishes the verified object only if the original row still holds the
// same version and bytes. Blob rollback and old-object cleanup use the same row locks.
func (s *Store) syncImage(ctx context.Context, j mediaJob, repair bool) error {
	var original wikiImage
	var ref wikiRef
	var absent bool
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		original, err = s.loadWikiImage(ctx, tx, j, true)
		absent = errors.Is(err, sql.ErrNoRows)
		if err != nil && !absent {
			return err
		}
		ref, err = s.wikiRef(ctx, tx, j, true)
		if err != nil {
			return err
		}
		if absent {
			return s.cleanWikiRef(ctx, tx, j, ref)
		}
		return nil
	})
	if err != nil || absent {
		return err
	}
	matches := ref.id != "" && ref.version == original.version
	if s.mediaMode == "restore" {
		if len(original.data) > 0 {
			return nil
		}
		if !matches {
			return mediaassets.ErrUnavailable
		}
		body, err := s.objects.ReadWiki(ctx, j.module, ref.id)
		if err != nil {
			return err
		}
		return s.WithTx(ctx, func(tx *sql.Tx) error {
			current, err := s.loadWikiImage(ctx, tx, j, true)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			now, err := s.wikiRef(ctx, tx, j, true)
			if err != nil {
				return err
			}
			if current.version != original.version || len(current.data) > 0 || now != ref {
				return nil
			}
			return s.setImageBytes(ctx, tx, j, body)
		})
	}
	if len(original.data) == 0 {
		if !matches {
			return mediaassets.ErrUnavailable
		}
		return nil
	}
	if matches && !repair && s.mediaMode == "mirror" {
		return nil
	}
	if j.module == mediaassets.WikiCover && mediaassets.Digest(original.data) != original.version {
		return mediaassets.ErrInvalid
	}
	if matches && !repair && s.mediaMode == "object" {
		stored, err := s.objects.ReadWiki(ctx, j.module, ref.id)
		if err == nil && bytes.Equal(stored, original.data) {
			return s.WithTx(ctx, func(tx *sql.Tx) error {
				current, err := s.loadWikiImage(ctx, tx, j, true)
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				if err != nil {
					return err
				}
				now, err := s.wikiRef(ctx, tx, j, true)
				if err != nil {
					return err
				}
				if now != ref || current.version != original.version || !bytes.Equal(current.data, stored) {
					return nil
				}
				return s.setImageBytes(ctx, tx, j, []byte{})
			})
		}
	}
	stage, err := s.objects.StageWiki(ctx, j.module, original.mime, original.data)
	if err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		current, err := s.loadWikiImage(ctx, tx, j, true)
		if errors.Is(err, sql.ErrNoRows) {
			return s.objects.RetireWiki(ctx, tx, j.module, stage.ID)
		}
		if err != nil {
			return err
		}
		if current.version != original.version || !bytes.Equal(current.data, original.data) {
			return s.objects.RetireWiki(ctx, tx, j.module, stage.ID)
		}
		old, err := s.wikiRef(ctx, tx, j, true)
		if err != nil {
			return err
		}
		if err = s.objects.PublishWiki(ctx, tx, stage); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO wiki_media_refs (tenant_id,module,source_id,source_version,asset_id) VALUES(?,?,?,?,?)
			ON DUPLICATE KEY UPDATE source_version=VALUES(source_version),asset_id=VALUES(asset_id)`, tenant.DefaultTenantID, j.module, j.id, current.version, stage.ID); err != nil {
			return err
		}
		if err = s.objects.RetireWiki(ctx, tx, j.module, old.id); err != nil {
			return err
		}
		if s.mediaMode == "object" {
			return s.setImageBytes(ctx, tx, j, []byte{})
		}
		return nil
	})
}

func (s *Store) candidates(ctx context.Context, module, after string) ([]mediaJob, error) {
	var from, id, version, blob string
	if module == mediaassets.WikiCover {
		from, id, version, blob = "wiki_channel_covers w", "w.channel_id", "w.digest", "w.image"
	} else {
		from, id, version, blob = "wiki_users w", "w.id", "CAST(w.profile_at AS CHAR)", "w.avatar"
	}
	where := "(r.asset_id IS NULL OR r.source_version<>" + version + ")"
	switch s.mediaMode {
	case "object":
		where = "(" + where + " OR OCTET_LENGTH(" + blob + ")>0)"
	case "restore":
		where = "OCTET_LENGTH(" + blob + ")=0"
	}
	q := "SELECT " + id + " FROM " + from + " LEFT JOIN wiki_media_refs r ON r.tenant_id=? AND r.module=? AND r.source_id=" + id +
		" WHERE " + id + ">? AND " + blob + " IS NOT NULL AND " + where + " ORDER BY " + id + " LIMIT 8"
	rows, err := s.DB.QueryContext(ctx, q, tenant.DefaultTenantID, module, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mediaJob
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out = append(out, mediaJob{module, key})
	}
	return out, rows.Err()
}

// SweepWikiMedia is bounded. An unavailable object cannot starve later source IDs.
func (s *Store) SweepWikiMedia(ctx context.Context, cursors map[string]string) (bool, error) {
	if s.objects == nil {
		return false, nil
	}
	worked := false
	var problems []error
	for _, module := range []string{mediaassets.WikiCover, mediaassets.WikiAvatar} {
		jobs, err := s.candidates(ctx, module, cursors[module])
		if err != nil {
			return false, err
		}
		if len(jobs) == 0 {
			cursors[module] = ""
		}
		for _, job := range jobs {
			worked = true
			cursors[module] = job.id
			if err := s.syncImage(ctx, job, false); err != nil {
				problems = append(problems, err)
			}
		}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT r.module,r.source_id FROM wiki_media_refs r WHERE r.tenant_id=? AND
		((r.module='wiki-cover' AND NOT EXISTS(SELECT 1 FROM wiki_channel_covers c WHERE c.channel_id=r.source_id))
		OR (r.module='wiki-avatar' AND NOT EXISTS(SELECT 1 FROM wiki_users u WHERE u.id=r.source_id AND u.avatar IS NOT NULL))) LIMIT 8`, tenant.DefaultTenantID)
	if err != nil {
		return worked, err
	}
	var old []mediaJob
	for rows.Next() {
		var j mediaJob
		if err := rows.Scan(&j.module, &j.id); err != nil {
			rows.Close()
			return worked, err
		}
		old = append(old, j)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return worked, err
	}
	for _, j := range old {
		worked = true
		if err := s.syncImage(ctx, j, false); err != nil {
			problems = append(problems, err)
		}
	}
	return worked, errors.Join(problems...)
}
func (s *Store) RunWikiMedia(ctx context.Context, logger *slog.Logger) error {
	if s.objects == nil {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	cursor := map[string]string{}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case j := <-s.mediaJobs:
			err := s.syncImage(ctx, j, true)
			s.mediaMu.Lock()
			if err != nil {
				s.mediaPending[j] = time.Now().Add(30 * time.Second)
			} else {
				delete(s.mediaPending, j)
			}
			s.mediaMu.Unlock()
			if err != nil && ctx.Err() == nil {
				logger.Warn("Wiki 图片对象同步将重试", "module", j.module)
			}
		case <-timer.C:
			work, err := s.SweepWikiMedia(ctx, cursor)
			delay := 30 * time.Second
			if work {
				delay = 2 * time.Second
			}
			if err != nil {
				delay = 30 * time.Second
				if ctx.Err() == nil {
					logger.Warn("Wiki 图片迁移暂缓")
				}
			}
			timer.Reset(delay)
		}
	}
}

// Image metadata is joined into the authorized source query. Reading it in the
// same snapshot keeps a concurrently replaced image from losing its reference.
const wikiMediaColumns = `,COALESCE(o.object_id,''),COALESCE(o.backend,''),COALESCE(o.digest,''),COALESCE(o.size_bytes,0)`

func wikiMediaJoin(source, version string) string {
	return ` LEFT JOIN wiki_media_refs r ON r.tenant_id=? AND r.module=? AND r.source_id=` + source + ` AND r.source_version=` + version +
		` LEFT JOIN media_objects o ON o.id=r.asset_id AND o.tenant_id=r.tenant_id AND o.module=r.module AND o.status='active' `
}

// Only a row already admitted by the cover visibility or avatar privacy query reaches here.
func (s *Store) readWikiImage(ctx context.Context, module, id string, legacy []byte, ref mediaassets.WikiObjectRef) ([]byte, error) {
	if s.objects == nil || (len(legacy) > 0 && s.mediaMode == "restore") {
		return legacy, nil
	}
	if ref.Key != "" && (len(legacy) == 0 || mediaassets.Digest(legacy) == ref.Digest) {
		data, err := s.objects.ReadWikiObject(ctx, module, ref)
		if err == nil {
			return data, nil
		}
	}
	if len(legacy) > 0 {
		if s.mediaMode != "restore" {
			s.notifyMedia(module, id)
		}
		return legacy, nil
	}
	return nil, mediaassets.ErrUnavailable
}

// MediaProgress reports byte-presence counts so an operator can verify that a previous
// binary is able to read every externalized image before rolling back.
type MediaProgress struct {
	Mode                   string `json:"mode"`
	CoversAwaitingRestore  int64  `json:"covers_awaiting_restore"`
	AvatarsAwaitingRestore int64  `json:"avatars_awaiting_restore"`
	CoversAwaitingMirror   int64  `json:"covers_awaiting_mirror"`
	AvatarsAwaitingMirror  int64  `json:"avatars_awaiting_mirror"`
	LegacyBlobsReady       bool   `json:"legacy_blobs_ready"`
}

func (s *Store) MediaProgress(ctx context.Context) (MediaProgress, error) {
	p := MediaProgress{Mode: s.mediaMode}
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN OCTET_LENGTH(w.image)=0 THEN 1 END),COUNT(CASE WHEN r.asset_id IS NULL OR r.source_version<>w.digest THEN 1 END)
		FROM wiki_channel_covers w LEFT JOIN wiki_media_refs r ON r.tenant_id=? AND r.module='wiki-cover' AND r.source_id=w.channel_id`, tenant.DefaultTenantID).
		Scan(&p.CoversAwaitingRestore, &p.CoversAwaitingMirror)
	if err != nil {
		return p, err
	}
	err = s.DB.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN OCTET_LENGTH(w.avatar)=0 THEN 1 END),COUNT(CASE WHEN r.asset_id IS NULL OR r.source_version<>CAST(w.profile_at AS CHAR) THEN 1 END)
		FROM wiki_users w LEFT JOIN wiki_media_refs r ON r.tenant_id=? AND r.module='wiki-avatar' AND r.source_id=w.id WHERE w.avatar IS NOT NULL`, tenant.DefaultTenantID).
		Scan(&p.AvatarsAwaitingRestore, &p.AvatarsAwaitingMirror)
	p.LegacyBlobsReady = err == nil && p.CoversAwaitingRestore == 0 && p.AvatarsAwaitingRestore == 0
	return p, err
}
