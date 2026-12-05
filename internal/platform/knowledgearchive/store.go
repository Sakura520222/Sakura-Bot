// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package knowledgearchive captures Telegram channel source changes under
// the lifetime of a managed-chat binding.
package knowledgearchive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const DefaultPageSize = 50
const MaxPageSize = 100

var ErrArchiveChatUnavailable = errors.New("archive channel is no longer bound")
var ErrInvalidMutation = errors.New("invalid channel archive mutation")

type Store struct {
	onPause      func(context.Context, *database.TenantTx, tenant.ManagedChat) error
	onChange     func(context.Context, *database.TenantTx, tenant.ManagedChat, int64, int64, bool) error
	captureSince func(context.Context, *database.TenantTx, tenant.ManagedChat) (int64, error)
	onCapture    func(context.Context, *database.TenantTx, tenant.ManagedChat, int64, int64, bool) error
	db           *database.ScopedDB
	dialect      database.Dialect
	now          func() time.Time
}

func NewStore(db *database.ScopedDB, dialect database.Dialect) *Store {
	return &Store{db: db, dialect: dialect, now: time.Now}
}

// WithSourceCapture permits authorized index enrollment to use the same
// source history while keeping the private archive's UI settings separate.
// The callback returns the earliest admitted Telegram publication second.
func (s *Store) WithSourceCapture(since func(context.Context, *database.TenantTx, tenant.ManagedChat) (int64, error), change func(context.Context, *database.TenantTx, tenant.ManagedChat, int64, int64, bool) error) *Store {
	clone := *s
	clone.captureSince = since
	clone.onCapture = change
	return &clone
}

// WithChangeHook publishes accepted changes in the same transaction as their source revision.
func (s *Store) WithChangeHook(h func(context.Context, *database.TenantTx, tenant.ManagedChat, int64, int64, bool) error) *Store {
	clone := *s
	if s.onChange == nil {
		clone.onChange = h
	} else if h != nil {
		clone.onChange = func(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, msg, revision int64, deleted bool) error {
			if err := s.onChange(ctx, tx, chat, msg, revision, deleted); err != nil {
				return err
			}
			return h(ctx, tx, chat, msg, revision, deleted)
		}
	}
	return &clone
}

// WithPauseHook withdraws dependent history grants in the same transaction as closing the archive.
func (s *Store) WithPauseHook(h func(context.Context, *database.TenantTx, tenant.ManagedChat) error) *Store {
	clone := *s
	if s.onPause == nil {
		clone.onPause = h
	} else if h != nil {
		clone.onPause = func(c context.Context, tx *database.TenantTx, chat tenant.ManagedChat) error {
			if err := s.onPause(c, tx, chat); err != nil {
				return err
			}
			return h(c, tx, chat)
		}
	}
	return &clone
}

type State struct {
	Enabled      bool  `json:"enabled"`
	EnabledSince int64 `json:"enabled_since"`
	Revision     int64 `json:"revision"`
}

type Mutation struct {
	ProtectionKnown bool `json:"protection_known,omitempty"`
	Protected       bool `json:"protected,omitempty"`
	MessageID       int64
	PublishedAt     int64
	Deleted         bool
	Text            string
	ChangedAt       int64
}

type Cursor struct {
	Revision  int64 `json:"revision"`
	MessageID int64 `json:"message_id"`
}

type Source struct {
	MessageID   int64  `json:"message_id"`
	Revision    int64  `json:"revision"`
	PublishedAt int64  `json:"published_at"`
	Deleted     bool   `json:"deleted"`
	Text        string `json:"text,omitempty"`
}

type Page struct {
	Items   []Source `json:"items"`
	Next    Cursor   `json:"next"`
	HasMore bool     `json:"has_more"`
}

func validateChat(ctx context.Context, chat tenant.ManagedChat) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if tid != chat.TenantID {
		return tenant.ErrCrossTenantAccess
	}
	if chat.ID == "" || chat.CommunityID == "" || chat.ChatType != tenant.ChatTypeChannel || !chat.Enabled {
		return ErrArchiveChatUnavailable
	}
	return nil
}

type rowQueryer interface {
	QueryRowContext(context.Context, string, ...any) (*sql.Row, error)
}

func readState(ctx context.Context, db rowQueryer, chat tenant.ManagedChat) (State, bool, error) {
	return readStateQuery(ctx, db, chat, "")
}

func readStateQuery(ctx context.Context, db rowQueryer, chat tenant.ManagedChat, lock string) (State, bool, error) {
	row, err := db.QueryRowContext(ctx, `
		SELECT enabled, enabled_since, revision FROM private_knowledge_archives
		WHERE tenant_id = ? AND community_id = ? AND managed_chat_id = ?
	`+lock, chat.TenantID, chat.CommunityID, chat.ID)
	var state State
	if err != nil {
		return state, false, err
	}
	err = row.Scan(&state.Enabled, &state.EnabledSince, &state.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return state, false, nil
	}
	return state, err == nil, err
}

func (s *Store) State(ctx context.Context, chat tenant.ManagedChat) (State, error) {
	if err := validateChat(ctx, chat); err != nil {
		return State{}, err
	}
	state, _, err := readState(ctx, s.db, chat)
	return state, err
}

// lockChat serializes archive changes, settings and unbinding on the parent
// row. Lock the parent before touching its cascading archive rows.
func (s *Store) lockChat(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat) error {
	query := `SELECT id FROM managed_chats
		WHERE tenant_id = ? AND community_id = ? AND id = ?
		  AND telegram_chat_id = ? AND chat_type = 'channel' AND enabled = TRUE`
	if s.dialect == database.DialectMySQL {
		query += " FOR UPDATE"
	}
	row, err := tx.QueryRowContext(ctx, query, chat.TenantID, chat.CommunityID, chat.ID, chat.TelegramChatID)
	if err != nil {
		return err
	}
	var id string
	if err = row.Scan(&id); errors.Is(err, sql.ErrNoRows) {
		return ErrArchiveChatUnavailable
	}
	return err
}

func (s *Store) SetEnabled(ctx context.Context, chat tenant.ManagedChat, enabled bool) (State, error) {
	if err := validateChat(ctx, chat); err != nil {
		return State{}, err
	}
	var state State
	err := s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lockChat(ctx, tx, chat); err != nil {
			return err
		}
		current, exists, err := readState(ctx, tx, chat)
		if err != nil {
			return err
		}
		state = current
		if state.Enabled == enabled {
			return nil
		}
		state.Enabled = enabled
		if enabled {
			state.EnabledSince = s.now().Unix()
		}
		if exists {
			_, err = tx.ExecContext(ctx, `
				UPDATE private_knowledge_archives SET enabled = ?, enabled_since = ?
				WHERE tenant_id = ? AND community_id = ? AND managed_chat_id = ?
			`, enabled, state.EnabledSince, chat.TenantID, chat.CommunityID, chat.ID)
		} else {
			_, err = tx.ExecContext(ctx, `
				INSERT INTO private_knowledge_archives (tenant_id, community_id, managed_chat_id, enabled, enabled_since, revision)
				VALUES (?, ?, ?, ?, ?, 0)
			`, chat.TenantID, chat.CommunityID, chat.ID, enabled, state.EnabledSince)
		}
		if err == nil && !enabled && s.onPause != nil {
			return s.onPause(ctx, tx, chat)
		}
		return err
	})
	return state, err
}

// Apply records one Telegram channel update. PTS deduplicates updates for a
// message. The archive revision is assigned at commit order so a late event
// for a different message still becomes visible to polling clients.
func (s *Store) Apply(ctx context.Context, chat tenant.ManagedChat, pts int64, changes []Mutation) error {
	for _, c := range changes {
		if pts > 0 && c.MessageID > 0 && (c.ProtectionKnown && c.Protected || c.Deleted && s.captureSince != nil && s.dialect == database.DialectMySQL) {
			if err := s.BlockTelegramEvidence(ctx, chat, c.MessageID); err != nil {
				return err
			}
		}
	}
	return s.apply(ctx, chat, pts, 0, changes)
}

// ApplyBotPost orders Webhook edits by Telegram edit date and update ID. PTS
// and Bot API update IDs belong to different sequences and cannot be compared.
func (s *Store) ApplyBotPost(ctx context.Context, chat tenant.ManagedChat, updateID int64, change Mutation) error {
	if updateID <= 0 || change.ChangedAt < change.PublishedAt || change.Deleted {
		return ErrInvalidMutation
	}
	if change.ProtectionKnown && change.Protected {
		if err := s.BlockTelegramEvidence(ctx, chat, change.MessageID); err != nil {
			return err
		}
	}
	return s.apply(ctx, chat, 0, updateID, []Mutation{change})
}

func (s *Store) apply(ctx context.Context, chat tenant.ManagedChat, pts, updateID int64, changes []Mutation) error {
	if err := validateChat(ctx, chat); err != nil {
		return err
	}
	if pts <= 0 && updateID <= 0 || len(changes) == 0 {
		return ErrInvalidMutation
	}
	for _, change := range changes {
		if change.MessageID <= 0 || !change.Deleted && (change.PublishedAt <= 0 ||
			len(change.Text) > vectorstore.MaxTextBytes || !utf8.ValidString(change.Text)) {
			return ErrInvalidMutation
		}
	}
	// Common path for channels without an archive avoids acquiring locks.
	_, exists, err := readState(ctx, s.db, chat)
	if err != nil || (!exists && s.captureSince == nil) {
		return err
	}
	return s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lockChat(ctx, tx, chat); err != nil {
			return err
		}
		state, exists, err := readState(ctx, tx, chat)
		if err != nil {
			return err
		}
		privateObserved := state.Enabled || state.EnabledSince > 0
		captureOnly := false
		if !state.Enabled && s.captureSince != nil {
			since, err := s.captureSince(ctx, tx, chat)
			if err != nil {
				return err
			}
			if since > 0 {
				if !exists {
					_, err := tx.ExecContext(ctx, `INSERT INTO private_knowledge_archives
						(tenant_id,community_id,managed_chat_id,enabled,enabled_since,revision) VALUES (?,?,?,FALSE,0,0)`,
						chat.TenantID, chat.CommunityID, chat.ID)
					if err != nil {
						return err
					}
					exists = true
				}
				state.Enabled, state.EnabledSince = true, since
				captureOnly = true
			}
		}
		if !exists {
			return nil
		}
		next := state.Revision + 1
		applied := false
		for _, change := range changes {
			if captureOnly && s.dialect == database.DialectMySQL && !change.Deleted && change.PublishedAt < state.EnabledSince {
				accepted, err := verifiedHistoryUpdates(ctx, tx, chat, change.MessageID)
				if err != nil {
					return err
				}
				if !accepted {
					continue
				}
				// An edit to an old private-index source cannot grant it to
				// Telegram group AI or the public evidence catalog.
				change.ProtectionKnown = false
			}
			changed, err := applyMutation(ctx, tx, chat, state, next, pts, updateID, change)
			if err != nil {
				return err
			}
			if changed && privateObserved && !captureOnly && s.onChange != nil {
				if err := s.onChange(ctx, tx, chat, change.MessageID, next, change.Deleted || change.Text == ""); err != nil {
					return err
				}
			}
			if changed && s.onCapture != nil {
				if err := s.onCapture(ctx, tx, chat, change.MessageID, next, change.Deleted || change.Text == ""); err != nil {
					return err
				}
			}
			applied = applied || changed
		}
		if !applied {
			return nil
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE private_knowledge_archives SET revision = ?
			WHERE tenant_id = ? AND community_id = ? AND managed_chat_id = ?
		`, next, chat.TenantID, chat.CommunityID, chat.ID)
		return err
	})
}

func applyMutation(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, state State, revision, pts, updateID int64, change Mutation) (bool, error) {
	if !state.Enabled && !change.Deleted && change.Text != "" {
		return false, nil
	}
	row, err := tx.QueryRowContext(ctx, `
		SELECT telegram_pts, published_at, deleted, content, revision FROM private_knowledge_sources
		WHERE tenant_id = ? AND community_id = ? AND managed_chat_id = ? AND telegram_message_id = ?
	`, chat.TenantID, chat.CommunityID, chat.ID, change.MessageID)
	if err != nil {
		return false, err
	}
	var oldPTS, publishedAt, previousRevision int64
	var deleted bool
	var oldContent string
	err = row.Scan(&oldPTS, &publishedAt, &deleted, &oldContent, &previousRevision)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if exists && (updateID == 0 && pts <= oldPTS || deleted && !change.Deleted) {
		return false, nil
	}
	if !exists && (!state.Enabled || !change.Deleted && change.PublishedAt < state.EnabledSince) {
		return false, nil
	}
	if updateID > 0 {
		pts = oldPTS
	}
	var clockExists bool
	if exists && change.ChangedAt > 0 {
		var apply bool
		apply, clockExists, err = acceptClock(ctx, tx, chat, change, updateID, publishedAt, oldContent)
		if err != nil || !apply {
			return false, err
		}
	}
	if change.Deleted {
		change.Text = ""
		change.PublishedAt = publishedAt
	}
	unchanged := exists && change.ChangedAt > 0 && oldContent == change.Text && deleted == change.Deleted
	if unchanged && change.ProtectionKnown && !change.Protected && !change.Deleted && change.Text != "" {
		// Newly confirmed shareability must reach the existing archive cursors.
		// A repeat observation of the same authorized version remains unchanged.
		row, err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM assistant_source_permissions
			WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_message_id=? AND revision=?)`,
			chat.TenantID, chat.CommunityID, chat.ID, change.MessageID, previousRevision)
		if err != nil {
			return false, err
		}
		if err := row.Scan(&unchanged); err != nil {
			return false, err
		}
	}
	if unchanged {
		_, err = tx.ExecContext(ctx, `UPDATE private_knowledge_sources SET telegram_pts=? WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_message_id=?`, pts, chat.TenantID, chat.CommunityID, chat.ID, change.MessageID)
	} else if exists {
		_, err = tx.ExecContext(ctx, `
			UPDATE private_knowledge_sources
			SET telegram_pts = ?, revision = ?, published_at = ?, deleted = ?, content = ?
			WHERE tenant_id = ? AND community_id = ? AND managed_chat_id = ? AND telegram_message_id = ?
		`, pts, revision, change.PublishedAt, change.Deleted, change.Text,
			chat.TenantID, chat.CommunityID, chat.ID, change.MessageID)
	} else {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO private_knowledge_sources
				(tenant_id, community_id, managed_chat_id, telegram_message_id, telegram_pts, revision, published_at, deleted, content)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, chat.TenantID, chat.CommunityID, chat.ID, change.MessageID, pts, revision, change.PublishedAt, change.Deleted, change.Text)
	}
	if err == nil && change.ChangedAt > 0 {
		err = saveClock(ctx, tx, chat, change, updateID, clockExists)
	}
	if err == nil && change.ProtectionKnown {
		allowed := !change.Protected && !change.Deleted && change.Text != ""
		// A replay of the same verified version must not revoke its Wiki evidence epoch.
		_, err = tx.ExecContext(ctx, `DELETE FROM assistant_source_permissions WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_message_id=?
			AND (?=FALSE OR revision<>(SELECT s.revision FROM private_knowledge_sources s WHERE s.tenant_id=? AND s.community_id=? AND s.managed_chat_id=? AND s.telegram_message_id=?))`, chat.TenantID, chat.CommunityID, chat.ID, change.MessageID, allowed, chat.TenantID, chat.CommunityID, chat.ID, change.MessageID)
		if err == nil && allowed {
			_, err = tx.ExecContext(ctx, `INSERT INTO assistant_source_permissions(tenant_id,community_id,managed_chat_id,telegram_message_id,revision)
			 SELECT s.tenant_id,s.community_id,s.managed_chat_id,s.telegram_message_id,s.revision FROM private_knowledge_sources s WHERE s.tenant_id=? AND s.community_id=? AND s.managed_chat_id=? AND s.telegram_message_id=? AND NOT EXISTS(SELECT 1 FROM assistant_source_permissions p WHERE p.tenant_id=s.tenant_id AND p.community_id=s.community_id AND p.managed_chat_id=s.managed_chat_id AND p.telegram_message_id=s.telegram_message_id)`, chat.TenantID, chat.CommunityID, chat.ID, change.MessageID)
		}
	}
	return !unchanged && err == nil, err
}

func (s *Store) List(ctx context.Context, chat tenant.ManagedChat, after Cursor, limit int) (Page, error) {
	if err := validateChat(ctx, chat); err != nil {
		return Page{}, err
	}
	if limit < 1 || limit > MaxPageSize || after.Revision < 0 || after.MessageID < 0 ||
		(after.Revision == 0) != (after.MessageID == 0) {
		return Page{}, fmt.Errorf("%w: invalid archive cursor or limit", ErrInvalidMutation)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT telegram_message_id, revision, published_at, deleted, content
		FROM private_knowledge_sources
		WHERE tenant_id = ? AND community_id = ? AND managed_chat_id = ?
		  AND (revision > ? OR (revision = ? AND telegram_message_id > ?))
		ORDER BY revision, telegram_message_id LIMIT ?
	`, chat.TenantID, chat.CommunityID, chat.ID, after.Revision, after.Revision, after.MessageID, limit+1)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	page := Page{Items: make([]Source, 0, limit), Next: after}
	for rows.Next() {
		if len(page.Items) == limit {
			page.HasMore = true
			break
		}
		var source Source
		if err := rows.Scan(&source.MessageID, &source.Revision, &source.PublishedAt, &source.Deleted, &source.Text); err != nil {
			return Page{}, err
		}
		// An edit can clear a caption and a later edit can restore it.
		// Consumers remove the index entry for either kind of empty source.
		source.Deleted = source.Deleted || source.Text == ""
		page.Items = append(page.Items, source)
		page.Next = Cursor{Revision: source.Revision, MessageID: source.MessageID}
	}
	return page, rows.Err()
}
