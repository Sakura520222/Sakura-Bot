package knowledgearchive

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// Shared excerpts are plain text only. External destinations are omitted from
// indexing, prompts, answers and citations. Only server-built internal references are clickable.
var sharedLinks = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]{1,20}://|(?:mailto|javascript|data|tg|tel):|www\.|(?:[\p{L}\p{N}_~-]+\.)+[a-z]{2,}(?:/|\b)|(?:[0-9]{1,3}\.){3}[0-9]{1,3})[^\s<>()\[\]]*`)

func SharedText(raw string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, raw)
	return strings.TrimSpace(sharedLinks.ReplaceAllString(clean, "[link omitted]"))
}

type sharedJob struct {
	id, lease      string
	chat           tenant.ManagedChat
	model          vectorstore.Model
	epoch          int64
	cursor         Cursor
	valid, enabled bool
}

type sharedEmbeddingBlocked struct{ error }

func (e *sharedEmbeddingBlocked) Unwrap() error { return e.error }

func (s *Sharing) Run(ctx context.Context, logger *slog.Logger) {
	delay := time.Duration(0)
	for {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		worked, err := s.ProcessOne(ctx)
		if err != nil && ctx.Err() == nil {
			logger.Warn("共享知识索引延后重试", "error", err)
		}
		delay = 4 * time.Second
		if !s.Ready() {
			delay = time.Minute
		}
		if worked {
			delay = 250 * time.Millisecond
		}
	}
}

func (s *Sharing) ProcessOne(ctx context.Context) (bool, error) {
	if s.vectors == nil {
		return false, nil
	}
	now := s.archive.now()
	var j sharedJob
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT id,tenant_id FROM shared_knowledge_indexes WHERE available_at<=? ORDER BY available_at,id LIMIT 1`, now.UnixMilli()).Scan(&j.id, &j.chat.TenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: j.chat.TenantID})
	j.lease = database.NewUUIDv7Hex()
	res, err := s.archive.db.ExecContext(ctx, `UPDATE shared_knowledge_indexes SET lease_id=?,available_at=? WHERE tenant_id=? AND id=? AND available_at<=?`, j.lease, now.Add(time.Minute).UnixMilli(), j.chat.TenantID, j.id, now.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	row, err := s.archive.db.QueryRowContext(ctx, `SELECT j.community_id,j.managed_chat_id,j.model_id,j.dimension,j.space_epoch,j.cursor_revision,j.cursor_message_id,
		(g.id IS NOT NULL AND g.state='approved' AND g.active_marker=1 AND c.id IS NOT NULL),COALESCE(a.enabled=TRUE AND c.enabled=TRUE AND t.status='active',FALSE)
		FROM shared_knowledge_indexes j LEFT JOIN shared_knowledge_grants g ON g.id=j.id AND g.tenant_id=j.tenant_id
		LEFT JOIN managed_chats c ON c.id=j.managed_chat_id AND c.tenant_id=j.tenant_id AND c.community_id=j.community_id
		LEFT JOIN private_knowledge_archives a ON a.tenant_id=j.tenant_id AND a.community_id=j.community_id AND a.managed_chat_id=j.managed_chat_id
		LEFT JOIN tenants t ON t.id=j.tenant_id WHERE j.tenant_id=? AND j.id=? AND j.lease_id=?`, j.chat.TenantID, j.id, j.lease)
	if err == nil {
		err = row.Scan(&j.chat.CommunityID, &j.chat.ID, &j.model.ID, &j.model.Dimension, &j.epoch, &j.cursor.Revision, &j.cursor.MessageID, &j.valid, &j.enabled)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	j.chat.Enabled = true
	j.chat.ChatType = tenant.ChatTypeChannel
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err = s.syncShared(bounded, j)
	if err == nil {
		return true, nil
	}
	var cleanupErr error
	var blocked *sharedEmbeddingBlocked
	if errors.As(err, &blocked) && ctx.Err() == nil {
		// A provider request can exhaust the indexing attempt's timeout. Give
		// deletions a short independent window while the original lease is live.
		cleanup, stop := context.WithTimeout(ctx, 8*time.Second)
		cleanupErr = s.removeStaleSharedRefs(cleanup, j)
		stop()
	}
	_, markErr := s.archive.db.ExecContext(ctx, `UPDATE shared_knowledge_indexes SET lease_id='',available_at=? WHERE tenant_id=? AND id=? AND lease_id=?`, s.archive.now().Add(30*time.Second).UnixMilli(), j.chat.TenantID, j.id, j.lease)
	if errors.Is(err, ErrSharedQuota) || errors.Is(err, ErrSharedChanged) {
		err = nil
	}
	return true, errors.Join(err, cleanupErr, markErr)
}

func (s *Sharing) syncShared(ctx context.Context, j sharedJob) error {
	scope, err := vectorstore.NewSharedScope(ctx, &j.chat, j.model, j.id)
	if err != nil {
		return err
	}
	rotate := j.valid && s.Ready() && s.epoch > j.epoch
	usable := j.valid && j.enabled && s.Ready() && j.model == s.model && j.epoch == s.epoch
	var src Source
	var vec []float32
	var size int64
	var skipped bool
	if usable {
		row, err := s.archive.db.QueryRowContext(ctx, `SELECT telegram_message_id,revision,deleted,content FROM private_knowledge_sources s
			WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND (revision>? OR (revision=? AND telegram_message_id>?))
			`+trustedSharedRevision+` AND EXISTS(SELECT 1`+liveGrantJoin+` AND g.tenant_id=? AND g.id=?)
			ORDER BY revision,telegram_message_id LIMIT 1`, j.chat.TenantID, j.chat.CommunityID, j.chat.ID, j.cursor.Revision, j.cursor.Revision, j.cursor.MessageID, j.chat.TenantID, j.id)
		if err != nil {
			return err
		}
		err = row.Scan(&src.MessageID, &src.Revision, &src.Deleted, &src.Text)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		src.Text = SharedText(src.Text)
		if !src.Deleted && src.Text != "" {
			size = int64(len(src.Text)) + int64(j.model.Dimension)*4
			var count, total, old int64
			row, err := s.archive.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(storage_bytes),0),COALESCE(MAX(CASE WHEN message_id=? THEN storage_bytes ELSE 0 END),0)
				FROM shared_knowledge_refs WHERE tenant_id=? AND grant_id=?`, src.MessageID, j.chat.TenantID, j.id)
			if err != nil {
				return err
			}
			if err = row.Scan(&count, &total, &old); err != nil {
				return err
			}
			skipped = total-old+size > s.limits.MaxBytes || (old == 0 && count >= int64(s.limits.MaxItems)) || int64(len(src.Text)) > s.limits.DailyBytes
			if !skipped {
				err = s.archive.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
					row, err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+liveGrantJoin+` AND g.tenant_id=? AND g.id=? AND j.lease_id=?)`, j.chat.TenantID, j.id, j.lease)
					if err != nil {
						return err
					}
					var approved bool
					if err = row.Scan(&approved); err != nil {
						return err
					}
					if !approved {
						return ErrSharedChanged
					}
					return s.reserveDaily(ctx, tx, j.chat.ID, int64(len(src.Text)), s.limits.DailyBytes, s.limits.DailyPosts)
				})
				if err != nil {
					if errors.Is(err, ErrSharedQuota) {
						return &sharedEmbeddingBlocked{err}
					}
					return err
				}
				shareable, err := sharedRevisionShareable(ctx, s.archive.db, j.chat, src)
				if err != nil {
					return err
				}
				if shareable {
					vec, err = s.embed(ctx, src.Text)
					if err != nil {
						return &sharedEmbeddingBlocked{err}
					}
				}
			}
		}
	}
	// Only the job row is locked across external vector storage. Consent/revocation
	// changes the separate grant row and never waits for network I/O.
	return s.archive.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		current, err := s.lockSharedJob(ctx, tx, j)
		if err != nil || !current {
			return err
		}
		next := s.archive.now().Add(10 * time.Second)
		if !j.valid || rotate {
			if err = s.vectors.ClearArchive(ctx, scope); err != nil {
				return err
			}
			if !j.valid {
				_, err = tx.ExecContext(ctx, `DELETE FROM shared_knowledge_indexes WHERE tenant_id=? AND id=? AND lease_id=?`, j.chat.TenantID, j.id, j.lease)
				return err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM shared_knowledge_refs WHERE tenant_id=? AND grant_id=?`, j.chat.TenantID, j.id); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE shared_knowledge_indexes SET model_id=?,dimension=?,space_epoch=?,cursor_revision=0,cursor_message_id=0,lease_id='',available_at=0,skipped=0 WHERE tenant_id=? AND id=? AND lease_id=?`, s.model.ID, s.model.Dimension, s.epoch, j.chat.TenantID, j.id, j.lease)
			return err
		}
		if src.MessageID != 0 {
			doc := strconv.FormatInt(src.MessageID, 10)
			if len(vec) != 0 {
				// The permission may have changed during the external embedding.
				shareable, err := sharedRevisionShareable(ctx, tx, j.chat, src)
				if err != nil {
					return err
				}
				if !shareable {
					vec = nil
				}
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM shared_knowledge_refs WHERE tenant_id=? AND grant_id=? AND message_id=?`, j.chat.TenantID, j.id, src.MessageID); err != nil {
				return err
			}
			if len(vec) == 0 {
				err = s.vectors.Delete(ctx, scope, []string{doc})
			} else {
				err = s.vectors.Upsert(ctx, scope, []vectorstore.Point{{ID: doc, Text: strconv.FormatInt(src.Revision, 10), Vector: vec}})
				if err == nil {
					_, err = tx.ExecContext(ctx, `INSERT INTO shared_knowledge_refs(tenant_id,grant_id,message_id,revision,storage_bytes) VALUES(?,?,?,?,?)`, j.chat.TenantID, j.id, src.MessageID, src.Revision, size)
				}
			}
			if err != nil {
				return err
			}
			j.cursor = Cursor{Revision: src.Revision, MessageID: src.MessageID}
			next = s.archive.now()
		} else if usable {
			// A protection change can invalidate a reference without advancing
			// the archive revision, so the regular cursor may see no new source.
			if err := s.clearStaleSharedRefs(ctx, tx, j, scope); err != nil {
				return err
			}
		}
		delta := 0
		if skipped {
			delta = 1
		}
		_, err = tx.ExecContext(ctx, `UPDATE shared_knowledge_indexes SET cursor_revision=?,cursor_message_id=?,lease_id='',available_at=?,skipped=skipped+? WHERE tenant_id=? AND id=? AND lease_id=?`, j.cursor.Revision, j.cursor.MessageID, next.UnixMilli(), delta, j.chat.TenantID, j.id, j.lease)
		return err
	})
}

func sharedRevisionShareable(ctx context.Context, q rowQueryer, chat tenant.ManagedChat, src Source) (bool, error) {
	var allowed bool
	row, err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM private_knowledge_sources s
		WHERE s.tenant_id=? AND s.community_id=? AND s.managed_chat_id=? AND s.telegram_message_id=? AND s.revision=?
		  AND s.deleted=FALSE AND s.content<>'' `+trustedSharedRevision+`)`, chat.TenantID, chat.CommunityID, chat.ID, src.MessageID, src.Revision)
	if err != nil {
		return false, err
	}
	err = row.Scan(&allowed)
	return allowed, err
}

func (s *Sharing) lockSharedJob(ctx context.Context, tx *database.TenantTx, j sharedJob) (bool, error) {
	query := `SELECT id FROM shared_knowledge_indexes WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=?
		AND lease_id=? AND available_at>? AND model_id=? AND dimension=? AND space_epoch=?`
	if s.archive.dialect == database.DialectMySQL {
		query += " FOR UPDATE"
	}
	row, err := tx.QueryRowContext(ctx, query, j.chat.TenantID, j.chat.CommunityID, j.chat.ID, j.id, j.lease,
		s.archive.now().UnixMilli(), j.model.ID, j.model.Dimension, j.epoch)
	if err != nil {
		return false, err
	}
	var id string
	err = row.Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// removeStaleSharedRefs frees invalid vectors even when an earlier revision
// cannot be embedded. It leaves the index cursor untouched for normal retry.
func (s *Sharing) removeStaleSharedRefs(ctx context.Context, j sharedJob) error {
	scope, err := vectorstore.NewSharedScope(ctx, &j.chat, j.model, j.id)
	if err != nil {
		return err
	}
	return s.archive.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		current, err := s.lockSharedJob(ctx, tx, j)
		if err != nil || !current {
			return err
		}
		return s.clearStaleSharedRefs(ctx, tx, j, scope)
	})
}

func (s *Sharing) clearStaleSharedRefs(ctx context.Context, tx *database.TenantTx, j sharedJob, scope vectorstore.Scope) error {
	rows, err := tx.QueryContext(ctx, `SELECT f.message_id,f.revision FROM shared_knowledge_refs f
			WHERE f.tenant_id=? AND f.grant_id=? AND EXISTS(SELECT 1`+liveGrantJoin+`
			  AND g.tenant_id=f.tenant_id AND g.id=f.grant_id AND g.community_id=? AND g.managed_chat_id=?)
			AND NOT EXISTS(SELECT 1 FROM private_knowledge_sources s
			  WHERE s.tenant_id=f.tenant_id AND s.community_id=? AND s.managed_chat_id=?
			  AND s.telegram_message_id=f.message_id AND s.revision=f.revision AND s.deleted=FALSE
			  AND s.content<>'' `+trustedSharedRevision+`)
			ORDER BY f.message_id LIMIT 16`, j.chat.TenantID, j.id, j.chat.CommunityID, j.chat.ID, j.chat.CommunityID, j.chat.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var stale []struct{ message, revision int64 }
	var ids []string
	for rows.Next() {
		var ref struct{ message, revision int64 }
		if err := rows.Scan(&ref.message, &ref.revision); err != nil {
			return err
		}
		stale = append(stale, ref)
		ids = append(ids, strconv.FormatInt(ref.message, 10))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil || len(stale) == 0 {
		return err
	}
	if err := s.vectors.Delete(ctx, scope, ids); err != nil {
		return err
	}
	for _, ref := range stale {
		if _, err := tx.ExecContext(ctx, `DELETE FROM shared_knowledge_refs
				WHERE tenant_id=? AND grant_id=? AND message_id=? AND revision=?`,
			j.chat.TenantID, j.id, ref.message, ref.revision); err != nil {
			return err
		}
	}
	return nil
}
