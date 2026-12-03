// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package channelidentity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	ErrInvalidCursor    = errors.New("invalid channel mapping cursor")
	ErrOwnerRequired    = errors.New("original tenant owner required")
	ErrPendingChanged   = errors.New("pending channel mapping changed")
	ErrAssetUnavailable = errors.New("enabled tenant asset required")
)

func CanConfirm(tc tenant.Context) bool {
	return tc.TenantID == tenant.DefaultTenantID && tc.ActorID != "" && tc.HasRole(tenant.RoleTenantOwner)
}

type PendingMapping struct {
	ID        string `json:"id"`
	rowID     int64
	Reference string `json:"reference"`
	Status    string `json:"status"`
	Version   string `json:"version"`
}

type AssetChoice struct {
	ID     string `json:"id"`
	ChatID int64  `json:"chat_id,string"`
	Alias  string `json:"alias,omitempty"`
	Title  string `json:"title,omitempty"`
}

func safeAlias(raw string) string {
	alias := tenant.ExtractUsernameAlias(raw)
	if alias != "" && (strings.EqualFold(raw, alias) || strings.EqualFold(raw, "@"+alias)) {
		return "@" + alias
	}
	return ""
}

// Re-evaluate legacy values at the output boundary, including records created
// before MapKey began replacing invite URLs and other private references.
func displayRef(raw string) string {
	alias := tenant.ExtractUsernameAlias(raw)
	if alias != "" {
		for _, p := range []string{"", "@", "t.me/", "http://t.me/", "https://t.me/"} {
			if strings.EqualFold(raw, p+alias) {
				return "@" + alias
			}
		}
	}
	digest := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("#%x", digest[:8])
}

const pendingFields = `m.id, COALESCE(p.public_id,''), m.legacy_key, m.status, m.source, COALESCE(m.managed_chat_id,''), COALESCE(m.telegram_chat_id,0), DATE_FORMAT(m.updated_at,'%Y-%m-%d %H:%i:%s.%f')`
const mappingJoin = ` FROM channel_id_migration_map m LEFT JOIN channel_mapping_public_ids p ON p.mapping_id=m.id AND p.tenant_id=m.tenant_id `

func scanPending(row interface{ Scan(...any) error }) (PendingMapping, error) {
	var m PendingMapping
	var raw, source, asset, stamp string
	var chat int64
	err := row.Scan(&m.rowID, &m.ID, &raw, &m.Status, &source, &asset, &chat, &stamp)
	if err != nil {
		return m, err
	}
	m.Reference = displayRef(raw)
	m.Version = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d/%s/%s/%s/%d/%s", m.rowID, m.Status, source, asset, chat, stamp))))
	return m, nil
}

func assignMappingID(ctx context.Context, tx *sql.Tx, tenantID string, m *PendingMapping) error {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	// Concurrent replicas may discover the same row in the same order. Keep
	// the first UUID and return the committed mapping to every caller.
	_, err := tx.ExecContext(ctx, `INSERT INTO channel_mapping_public_ids(mapping_id,tenant_id,public_id) VALUES(?,?,?)
		ON DUPLICATE KEY UPDATE mapping_id=channel_mapping_public_ids.mapping_id`, m.rowID, tenantID, hex.EncodeToString(id[:]))
	if err != nil {
		return err
	}
	return tx.QueryRowContext(ctx, `SELECT public_id FROM channel_mapping_public_ids WHERE tenant_id=? AND mapping_id=?`, tenantID, m.rowID).Scan(&m.ID)
}

func Pending(ctx context.Context, db *sql.DB, after string, limit int) ([]PendingMapping, bool, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil || !CanConfirm(tc) {
		return nil, false, ErrOwnerRequired
	}
	if limit < 1 || limit > 100 {
		return nil, false, ErrInvalidCursor
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	var cursor int64
	if after != "" {
		err := tx.QueryRowContext(ctx, `SELECT mapping_id FROM channel_mapping_public_ids WHERE tenant_id=? AND public_id=?`, tc.TenantID, after).Scan(&cursor)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrInvalidCursor
		}
		if err != nil {
			return nil, false, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+pendingFields+mappingJoin+` WHERE m.tenant_id=? AND m.id>? AND m.status IN ('unresolved','conflict') ORDER BY m.id LIMIT ?`, tc.TenantID, cursor, limit+1)
	if err != nil {
		return nil, false, err
	}
	items := make([]PendingMapping, 0, limit)
	more := false
	for rows.Next() {
		if len(items) == limit {
			more = true
			break
		}
		m, err := scanPending(rows)
		if err != nil {
			rows.Close()
			return nil, false, err
		}
		items = append(items, m)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, false, err
	}
	for i := range items {
		if items[i].ID == "" {
			if err := assignMappingID(ctx, tx, tc.TenantID, &items[i]); err != nil {
				return nil, false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return items, more, nil
}

func Choices(ctx context.Context, db *sql.DB, after, search string, limit int) ([]AssetChoice, bool, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil || !CanConfirm(tc) {
		return nil, false, ErrOwnerRequired
	}
	if limit < 1 || limit > 100 || len(search) > 64 {
		return nil, false, errors.New("invalid page")
	}
	q := `SELECT id,telegram_chat_id,COALESCE(username,''),COALESCE(title,'') FROM managed_chats WHERE tenant_id=? AND enabled=TRUE AND id>?`
	args := []any{tc.TenantID, after}
	if search != "" {
		if id, err := strconv.ParseInt(search, 10, 64); err == nil {
			q += " AND telegram_chat_id=?"
			args = append(args, id)
		} else {
			query := strings.TrimPrefix(search, "@")
			q += " AND (LEFT(username,CHAR_LENGTH(?))=? OR LEFT(title,CHAR_LENGTH(?))=?)"
			args = append(args, query, query, search, search)
		}
	}
	rows, err := db.QueryContext(ctx, q+" ORDER BY id LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	items := make([]AssetChoice, 0, limit)
	for rows.Next() {
		var c AssetChoice
		var raw string
		if err := rows.Scan(&c.ID, &c.ChatID, &raw, &c.Title); err != nil {
			return nil, false, err
		}
		if len(items) == limit {
			return items, true, nil
		}
		c.Alias = safeAlias(raw)
		items = append(items, c)
	}
	return items, false, rows.Err()
}

func Confirm(ctx context.Context, db *sql.DB, id, version, assetID string) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil || !CanConfirm(tc) {
		return ErrOwnerRequired
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Recheck the tenant and any database-backed owner inside the write
	// transaction. Legacy deployment owners are authorized by the runtime.
	var active string
	err = tx.QueryRowContext(ctx, `SELECT status FROM tenants WHERE id=? FOR SHARE`, tc.TenantID).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) || err == nil && active != "active" {
		return ErrOwnerRequired
	}
	if err != nil {
		return err
	}
	if len(tc.ActorID) == 32 {
		var role string
		err = tx.QueryRowContext(ctx, `SELECT m.role FROM tenant_members m JOIN platform_users u ON u.id=m.user_id WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND u.status='active' FOR SHARE`, tc.TenantID, tc.ActorID).Scan(&role)
		if errors.Is(err, sql.ErrNoRows) || err == nil && role != tenant.RoleTenantOwner {
			return ErrOwnerRequired
		}
		if err != nil {
			return err
		}
	} else if !tc.HasRole(tenant.RolePlatformOwner) {
		return ErrOwnerRequired
	}
	m, err := scanPending(tx.QueryRowContext(ctx, `SELECT `+pendingFields+mappingJoin+` WHERE m.tenant_id=? AND p.public_id=? FOR UPDATE`, tc.TenantID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPendingChanged
	}
	if err != nil {
		return err
	}
	if m.Version != version || (m.Status != "unresolved" && m.Status != "conflict") {
		return ErrPendingChanged
	}
	var chat int64
	err = tx.QueryRowContext(ctx, `SELECT telegram_chat_id FROM managed_chats WHERE tenant_id=? AND id=? AND enabled=TRUE FOR SHARE`, tc.TenantID, assetID).Scan(&chat)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAssetUnavailable
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE channel_id_migration_map SET telegram_chat_id=?,managed_chat_id=?,source='owner_confirmed',status='linked' WHERE tenant_id=? AND id=?`, chat, assetID, tc.TenantID, m.rowID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO system_audit_logs (tenant_id,action,actor,target,params_summary,success,message) VALUES (?,'channel_mapping.confirm',?,?,?,TRUE,'历史频道映射已确认')`, tc.TenantID, tc.ActorID, id, fmt.Sprintf(`{"managed_chat_id":%q,"telegram_chat_id":"%d"}`, assetID, chat)); err != nil {
		return err
	}
	if err := audit.AppendTenantTx(ctx, tx, audit.Entry{Action: "channel_mapping.confirm", Actor: tc.ActorID, Target: id, Success: true}); err != nil {
		return err
	}
	return tx.Commit()
}
