// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package knowledgearchive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var ErrArchiveIndexDisabled = errors.New("private archive index is disabled")

type IndexSettings struct {
	Model        vectorstore.Model `json:"embedding"`
	CredentialID string            `json:"credential_id"`
}

type IndexState struct {
	IndexSettings
	Enabled  bool  `json:"enabled"`
	Revision int64 `json:"indexed_revision"`
	Retrying bool  `json:"retrying"`
	id       string
}

type EmbedFunc func(context.Context, IndexSettings, string) ([]float32, error)

type Indexer struct {
	archive  *Store
	platform *database.PlatformDB
	vectors  vectorstore.Store
	embed    EmbedFunc
}

func NewIndexer(archive *Store, platform *database.PlatformDB, vectors vectorstore.Store, embed EmbedFunc) *Indexer {
	return &Indexer{archive: archive, platform: platform, vectors: vectors, embed: embed}
}

func readIndexState(ctx context.Context, db rowQueryer, chat tenant.ManagedChat) (IndexState, error) {
	var s IndexState
	row, err := db.QueryRowContext(ctx, `SELECT j.id, j.model_id, j.dimension, j.credential_id, j.cursor_revision, j.failures
		FROM private_archive_indexes j JOIN managed_chats c ON c.tenant_id=j.tenant_id AND c.community_id=j.community_id AND c.id=j.managed_chat_id
		WHERE j.tenant_id=? AND j.community_id=? AND j.managed_chat_id=? AND j.active_marker=1 AND c.enabled=TRUE AND c.chat_type='channel'`,
		chat.TenantID, chat.CommunityID, chat.ID)
	if err != nil {
		return s, err
	}
	var failures int
	err = row.Scan(&s.id, &s.Model.ID, &s.Model.Dimension, &s.CredentialID, &s.Revision, &failures)
	if errors.Is(err, sql.ErrNoRows) {
		return IndexState{}, nil
	}
	s.Enabled = err == nil
	s.Retrying = failures > 0
	return s, err
}

func (i *Indexer) State(ctx context.Context, chat tenant.ManagedChat) (IndexState, error) {
	if err := validateChat(ctx, chat); err != nil {
		return IndexState{}, err
	}
	return readIndexState(ctx, i.archive.db, chat)
}

// Configure starts a fresh, isolated generation when the provider/model changes.
// Retired generations retain only routing information until their vectors have been cleared.
func (i *Indexer) Configure(ctx context.Context, chat tenant.ManagedChat, settings IndexSettings, enabled bool) (IndexState, error) {
	if err := validateChat(ctx, chat); err != nil {
		return IndexState{}, err
	}
	if enabled {
		if err := settings.Model.Validate(); err != nil {
			return IndexState{}, err
		}
	}
	var state IndexState
	err := i.archive.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := i.archive.lockChat(ctx, tx, chat); err != nil {
			return err
		}
		current, err := readIndexState(ctx, tx, chat)
		if err != nil {
			return err
		}
		if current.Enabled == enabled && (!enabled || current.IndexSettings == settings) {
			state = current
			return nil
		}
		if current.Enabled {
			_, err = tx.ExecContext(ctx, `UPDATE private_archive_indexes SET active_marker=NULL, lease_id='', available_at=0, credential_id='' WHERE tenant_id=? AND id=?`, chat.TenantID, current.id)
			if err != nil {
				return err
			}
		}
		if !enabled {
			return nil
		}
		state = IndexState{Enabled: true, IndexSettings: settings, id: database.NewUUIDv7Hex()}
		_, err = tx.ExecContext(ctx, `INSERT INTO private_archive_indexes
            (id,tenant_id,community_id,managed_chat_id,active_marker,model_id,dimension,credential_id)
            VALUES (?,?,?,?,1,?,?,?)`, state.id, chat.TenantID, chat.CommunityID, chat.ID, settings.Model.ID, settings.Model.Dimension, settings.CredentialID)
		return err
	})
	return state, err
}

type indexJob struct {
	id, lease string
	chat      tenant.ManagedChat
	settings  IndexSettings
	cursor    Cursor
	retire    bool
	failures  int
}

// ProcessOne discovers routing IDs at platform scope. All source reads and
// vector writes use the identified tenant. A crashed worker's lease expires.
func (i *Indexer) ProcessOne(ctx context.Context) (bool, error) {
	var j indexJob
	now := i.archive.now().UnixMilli()
	err := i.platform.Raw().QueryRowContext(ctx, `SELECT j.id,j.tenant_id FROM private_archive_indexes j JOIN tenants t ON t.id=j.tenant_id AND t.status='active'
        WHERE j.available_at <= ? ORDER BY j.available_at,j.id LIMIT 1`, now).Scan(&j.id, &j.chat.TenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: j.chat.TenantID})
	j.lease = database.NewUUIDv7Hex()
	res, err := i.archive.db.ExecContext(ctx, `UPDATE private_archive_indexes SET lease_id=?,available_at=?
        WHERE tenant_id=? AND id=? AND available_at <= ?`, j.lease, now+60000, j.chat.TenantID, j.id, now)
	if err != nil {
		return false, err
	}
	count, err := res.RowsAffected()
	if err != nil || count == 0 {
		return false, err
	}

	row, err := i.archive.db.QueryRowContext(ctx, `SELECT j.community_id,j.managed_chat_id,j.model_id,j.dimension,j.credential_id,
        j.cursor_revision,j.cursor_message_id,j.failures, (j.active_marker IS NULL OR c.id IS NULL)
        FROM private_archive_indexes j LEFT JOIN managed_chats c ON c.tenant_id=j.tenant_id AND c.community_id=j.community_id
          AND c.id=j.managed_chat_id AND c.enabled=TRUE AND c.chat_type='channel'
        WHERE j.tenant_id=? AND j.id=? AND j.lease_id=?`, j.chat.TenantID, j.id, j.lease)
	if err == nil {
		err = row.Scan(&j.chat.CommunityID, &j.chat.ID, &j.settings.Model.ID, &j.settings.Model.Dimension, &j.settings.CredentialID,
			&j.cursor.Revision, &j.cursor.MessageID, &j.failures, &j.retire)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	j.chat.Enabled = true
	j.chat.ChatType = tenant.ChatTypeChannel
	unitCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	err = i.syncOne(unitCtx, j)
	if err != nil && ctx.Err() == nil {
		backoff := min(5*time.Second<<min(j.failures, 6), 5*time.Minute)
		_, markErr := i.archive.db.ExecContext(ctx, `UPDATE private_archive_indexes SET lease_id='',failures=failures+1,available_at=?
            WHERE tenant_id=? AND id=? AND lease_id=?`, i.archive.now().Add(backoff).UnixMilli(), j.chat.TenantID, j.id, j.lease)
		return true, errors.Join(err, markErr)
	}
	return true, err
}

func (i *Indexer) syncOne(ctx context.Context, j indexJob) error {
	scope, err := vectorstore.NewArchiveScope(ctx, &j.chat, j.settings.Model, j.id)
	if err != nil {
		return err
	}
	var src *Source
	var vec []float32
	if !j.retire {
		page, err := i.archive.List(ctx, j.chat, j.cursor, 1)
		if err != nil {
			return err
		}
		if len(page.Items) > 0 {
			src = &page.Items[0]
			if !src.Deleted && strings.TrimSpace(src.Text) != "" {
				vec, err = i.embed(ctx, j.settings, src.Text)
				if err != nil {
					return err
				}
			}
		}
	}
	// Serialize only the vector mutation and cursor commit. DNS, provider
	// latency and credential lookups above consume no database connection.
	return i.archive.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		query := `SELECT id FROM private_archive_indexes WHERE tenant_id=? AND id=? AND lease_id=?`
		if i.archive.dialect == database.DialectMySQL {
			query += " FOR UPDATE"
		}
		row, err := tx.QueryRowContext(ctx, query, j.chat.TenantID, j.id, j.lease)
		if err != nil {
			return err
		}
		var id string
		err = row.Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if j.retire {
			if err := i.vectors.ClearArchive(ctx, scope); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM private_archive_indexes WHERE tenant_id=? AND id=? AND lease_id=?`, j.chat.TenantID, j.id, j.lease)
			return err
		}
		next := i.archive.now().Add(10 * time.Second)
		if src != nil {
			doc := strconv.FormatInt(src.MessageID, 10)
			if src.Deleted || strings.TrimSpace(src.Text) == "" {
				err = i.vectors.Delete(ctx, scope, []string{doc})
			} else {
				// A vector store can lag Telegram. Keep only a revision in the
				// payload; search reads the matching current source from MySQL.
				err = i.vectors.Upsert(ctx, scope, []vectorstore.Point{{ID: doc, Text: strconv.FormatInt(src.Revision, 10), Vector: vec}})
			}
			if err != nil {
				return err
			}
			next = i.archive.now()
			j.cursor = Cursor{Revision: src.Revision, MessageID: src.MessageID}
		}
		_, err = tx.ExecContext(ctx, `UPDATE private_archive_indexes SET lease_id='',failures=0,available_at=?,cursor_revision=?,cursor_message_id=?
            WHERE tenant_id=? AND id=? AND lease_id=?`, next.UnixMilli(), j.cursor.Revision, j.cursor.MessageID, j.chat.TenantID, j.id, j.lease)
		return err
	})
}

type SearchHit struct {
	Source
	Score float64 `json:"score"`
}

func (i *Indexer) Search(ctx context.Context, chat tenant.ManagedChat, text string, limit int) ([]SearchHit, error) {
	if strings.TrimSpace(text) == "" || len(text) > 4096 || limit < 1 || limit > vectorstore.MaxSearchSize {
		return nil, vectorstore.ErrInvalidInput
	}
	state, err := i.State(ctx, chat)
	if err != nil {
		return nil, err
	}
	if !state.Enabled {
		return nil, ErrArchiveIndexDisabled
	}
	scope, err := vectorstore.NewArchiveScope(ctx, &chat, state.Model, state.id)
	if err != nil {
		return nil, err
	}
	vec, err := i.embed(ctx, state.IndexSettings, text)
	if err != nil {
		return nil, err
	}
	hits, err := i.vectors.Search(ctx, scope, vec, limit)
	if err != nil {
		return nil, err
	}
	return i.currentHits(ctx, chat, state.id, hits)
}

func (i *Indexer) currentHits(ctx context.Context, chat tenant.ManagedChat, indexID string, hits []vectorstore.Result) ([]SearchHit, error) {
	result := make([]SearchHit, 0, len(hits))
	if len(hits) == 0 {
		return result, nil
	}
	args := []any{chat.TenantID, chat.CommunityID, chat.ID, indexID}
	type match struct{ msg, rev int64 }
	order := make([]match, 0, len(hits))
	score := make(map[match]float64, len(hits))
	for _, hit := range hits {
		msg, e1 := strconv.ParseInt(hit.ID, 10, 64)
		rev, e2 := strconv.ParseInt(hit.Text, 10, 64)
		if e1 != nil || e2 != nil || msg <= 0 || rev <= 0 {
			return nil, fmt.Errorf("invalid archive index reference")
		}
		key := match{msg, rev}
		args = append(args, msg)
		order = append(order, key)
		score[key] = hit.Score
	}
	rows, err := i.archive.db.QueryContext(ctx, `SELECT s.telegram_message_id,s.revision,s.published_at,s.content
        FROM private_knowledge_sources s JOIN private_archive_indexes j ON j.tenant_id=s.tenant_id
          AND j.community_id=s.community_id AND j.managed_chat_id=s.managed_chat_id
        JOIN managed_chats c ON c.tenant_id=s.tenant_id AND c.community_id=s.community_id AND c.id=s.managed_chat_id
        WHERE s.tenant_id=? AND s.community_id=? AND s.managed_chat_id=? AND j.id=? AND j.active_marker=1
          AND c.enabled=TRUE AND s.deleted=FALSE AND s.content<>'' AND s.telegram_message_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(hits)), ",")+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	valid := make(map[match]SearchHit, len(hits))
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.MessageID, &h.Revision, &h.PublishedAt, &h.Text); err != nil {
			return nil, err
		}
		k := match{h.MessageID, h.Revision}
		h.Score = score[k]
		valid[k] = h
	}
	for _, k := range order {
		if h, ok := valid[k]; ok {
			result = append(result, h)
		}
	}
	return result, rows.Err()
}
