// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package channelidentity migrates the original installation's channel references in place.
package channelidentity

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const batchSize = 64
const original = tenant.DefaultTenantID

type Report struct{ Scanned, Updated, Unresolved, Conflicts int }

type tableSource struct {
	table, pk, ref string
	community      bool
}

var sources = []tableSource{
	{"wiki_channels", "id", "id", false},
	{"summary_watermarks", "channel_key", "channel_key", false},
	{"channel_profiles", "channel_id", "channel_id", true},
	{"summaries", "id", "channel_id", true},
}

type mapping struct {
	chat             sql.NullInt64
	asset, community sql.NullString
	status, source   string
}

// Backfill uses identifiers from local peer caches and the original tenant's Wiki only.
// It never creates managed assets. Each batch commits its cursor and its rows together.
func Backfill(ctx context.Context, db *sql.DB, configured, peerPaths []string) (Report, error) {
	var report Report
	aliases := make(tenant.MapPeerLookup)
	merge := func(alias string, id int64) {
		if alias == "" {
			return
		}
		if previous, ok := aliases[alias]; ok && previous != id {
			id = 0
		}
		aliases[alias] = id
	}
	for _, path := range peerPaths {
		if path == "" {
			continue
		}
		peers, err := tenant.LoadPeerLookupFromFile(path)
		if err != nil {
			return report, err
		}
		for alias, id := range peers {
			merge(alias, id)
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT username,id FROM wiki_channels WHERE tenant_id=? AND username IS NOT NULL
 UNION ALL SELECT a.alias,c.id FROM wiki_channel_aliases a JOIN wiki_channels c ON c.id=a.channel_id AND c.tenant_id=a.tenant_id WHERE a.tenant_id=?`, original, original)
	if err != nil {
		return report, err
	}
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			rows.Close()
			return report, err
		}
		if id, ok := tenant.ParseTelegramChatID(raw); ok {
			merge(tenant.ExtractUsernameAlias(key), id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return report, err
	}
	for _, raw := range configured {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return report, err
		}
		_, err = resolve(ctx, tx, raw, aliases)
		if err != nil {
			tx.Rollback()
			return report, err
		}
		if err = tx.Commit(); err != nil {
			return report, err
		}
	}
	for _, src := range sources {
		for {
			done, delta, err := runBatch(ctx, db, src, aliases)
			if err != nil {
				return report, fmt.Errorf("backfill %s: %w", src.table, err)
			}
			report.Scanned += delta.Scanned
			report.Updated += delta.Updated
			report.Unresolved += delta.Unresolved
			report.Conflicts += delta.Conflicts
			if done {
				break
			}
		}
	}
	return report, nil
}

// Invalid references can contain invitation tokens or URL parameters. Keep only a fingerprint.
func MapKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if _, ok := tenant.ParseTelegramChatID(raw); ok && len(raw) <= 190 && !strings.ContainsAny(raw, "?#") {
		return raw
	}
	alias := tenant.ExtractUsernameAlias(raw)
	if alias != "" {
		for _, plain := range []string{alias, "@" + alias, "https://t.me/" + alias, "http://t.me/" + alias, "t.me/" + alias} {
			if strings.EqualFold(plain, raw) {
				return raw
			}
		}
	}
	return fmt.Sprintf("opaque:%x", sha256.Sum256([]byte(raw)))
}

func resolve(ctx context.Context, tx *sql.Tx, raw string, aliases tenant.MapPeerLookup) (mapping, error) {
	alias := tenant.ExtractUsernameAlias(raw)
	key := MapKey(raw)
	m := mapping{status: "unresolved", source: "unknown"}
	id, direct := tenant.ParseTelegramChatID(raw)
	switch {
	case direct:
		m.source = "direct_id"
	case alias != "":
		var found bool
		id, found = aliases[alias]
		if found {
			m.source = "offline_alias"
			if id == 0 {
				m.status = "conflict"
			}
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO channel_id_migration_map(tenant_id,legacy_key,username_alias) VALUES(?,?,?)
 ON DUPLICATE KEY UPDATE id=id`, original, key, alias)
	if err != nil {
		return m, err
	}
	var previous sql.NullInt64
	var previousAsset sql.NullString
	var status, source string
	err = tx.QueryRowContext(ctx, `SELECT telegram_chat_id,managed_chat_id,status,source FROM channel_id_migration_map WHERE tenant_id=? AND legacy_key=? FOR UPDATE`, original, key).Scan(&previous, &previousAsset, &status, &source)
	if err != nil {
		return m, err
	}
	if source == "owner_confirmed" {
		// Confirmation pins an asset UUID. Rebinding the same Telegram peer
		// creates a new asset, which needs a new explicit confirmation.
		m.chat, m.asset, m.source, m.status = previous, previousAsset, source, "conflict"
		if previous.Valid && previousAsset.Valid {
			err = tx.QueryRowContext(ctx, `SELECT community_id FROM managed_chats
				WHERE tenant_id=? AND id=? AND telegram_chat_id=? AND enabled=TRUE FOR SHARE`,
				original, previousAsset.String, previous.Int64).Scan(&m.community)
			if err == nil {
				m.status = "linked"
			} else if !errors.Is(err, sql.ErrNoRows) {
				return m, err
			}
		}
		id = 0
	} else if status == "conflict" || previous.Valid && (id != 0 && previous.Int64 != id || m.status == "conflict") {
		m.status = "conflict"
		id = 0
		m.chat = previous
	} else if id == 0 && previous.Valid {
		id = previous.Int64
		m.source = source
	}
	if id != 0 {
		m.chat = sql.NullInt64{Int64: id, Valid: true}
		m.status = "identified"
		err = tx.QueryRowContext(ctx, `SELECT id,community_id FROM managed_chats WHERE tenant_id=? AND telegram_chat_id=? AND enabled=TRUE FOR SHARE`, original, id).Scan(&m.asset, &m.community)
		if err == nil {
			m.status = "linked"
		} else if !errors.Is(err, sql.ErrNoRows) {
			return m, err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE channel_id_migration_map SET telegram_chat_id=?,managed_chat_id=?,status=?,source=? WHERE tenant_id=? AND legacy_key=?`, m.chat, m.asset, m.status, m.source, original, key)
	return m, err
}

func runBatch(ctx context.Context, db *sql.DB, src tableSource, aliases tenant.MapPeerLookup) (bool, Report, error) {
	var report Report
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, report, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO channel_backfill_cursors(tenant_id,source_table) VALUES(?,?) ON DUPLICATE KEY UPDATE last_key=last_key`, original, src.table)
	if err != nil {
		return false, report, err
	}
	var cursor string
	err = tx.QueryRowContext(ctx, `SELECT last_key FROM channel_backfill_cursors WHERE tenant_id=? AND source_table=? FOR UPDATE`, original, src.table).Scan(&cursor)
	if err != nil {
		return false, report, err
	}
	// Table and column names come exclusively from the fixed source list.
	community := "NULL"
	if src.community {
		community = "community_id"
	}
	q := "SELECT " + src.pk + "," + src.ref + ",telegram_chat_id,managed_chat_id," + community + " FROM " + src.table + " WHERE tenant_id=?"
	args := []any{original}
	if cursor != "" {
		q += " AND " + src.pk + ">?"
		args = append(args, cursor)
	}
	rows, err := tx.QueryContext(ctx, q+" ORDER BY "+src.pk+" LIMIT ? FOR UPDATE", append(args, batchSize)...)
	if err != nil {
		return false, report, err
	}
	var page []backfillRow
	for rows.Next() {
		var e backfillRow
		if err = rows.Scan(&e.pk, &e.raw, &e.chat, &e.asset, &e.community); err != nil {
			rows.Close()
			return false, report, err
		}
		page = append(page, e)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, report, err
	}
	for _, e := range page {
		report.Scanned++
		m, err := resolve(ctx, tx, e.raw, aliases)
		if err != nil {
			return false, report, err
		}
		if m.status == "conflict" {
			report.Conflicts++
			continue
		}
		if !m.chat.Valid {
			report.Unresolved++
			continue
		}
		updated, conflict, err := applyMapping(ctx, tx, src, e, m)
		if err != nil {
			return false, report, err
		}
		if updated {
			report.Updated++
		}
		if conflict {
			report.Conflicts++
		}
	}
	done := len(page) < batchSize
	cursor = ""
	if !done {
		cursor = page[len(page)-1].pk
	}
	_, err = tx.ExecContext(ctx, `UPDATE channel_backfill_cursors SET last_key=? WHERE tenant_id=? AND source_table=?`, cursor, original, src.table)
	if err != nil {
		return false, report, err
	}
	return done, report, tx.Commit()
}

type channelColumns struct {
	chat             sql.NullInt64
	asset, community sql.NullString
}

type backfillRow struct {
	pk, raw string
	channelColumns
}

// claimedValue retains foreign writes, including a column that another writer cleared.
// Only a confirmed mapping may supersede a previous, still-matching migration write.
func claimedValue[T comparable](current, target, proof, empty T, confirmed, placeholder bool) (T, T, bool) {
	if proof != empty && current != proof {
		return current, proof, false
	}
	if current == target {
		return current, proof, true
	}
	if target == empty || current != empty && !placeholder && !(confirmed && current == proof) {
		return current, proof, false
	}
	return target, target, true
}

func applyMapping(ctx context.Context, tx *sql.Tx, src tableSource, row backfillRow, m mapping) (updated, conflict bool, err error) {
	// Hash both keys: some older string primary keys contain Telegram invitation URLs.
	pkHash, refHash := sha256.Sum256([]byte(row.pk)), sha256.Sum256([]byte(row.raw))
	var priorHash []byte
	var proof channelColumns
	err = tx.QueryRowContext(ctx, `SELECT ref_hash,written_chat,written_asset,written_community FROM channel_backfill_writes
		WHERE tenant_id=? AND source_table=? AND row_hash=? FOR UPDATE`, original, src.table, pkHash[:]).Scan(&priorHash, &proof.chat, &proof.asset, &proof.community)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, false, err
	}
	if exists && !bytes.Equal(priorHash, refHash[:]) {
		return false, true, nil
	}
	if proof.community.Valid && proof.community != row.community {
		return false, true, nil
	}

	confirmed := m.source == "owner_confirmed"
	next := row.channelColumns
	var chatOK, assetOK bool
	next.chat, proof.chat, chatOK = claimedValue(row.chat, m.chat, proof.chat, sql.NullInt64{}, confirmed, false)
	next.asset, proof.asset, assetOK = claimedValue(row.asset, m.asset, proof.asset, sql.NullString{}, confirmed, false)
	if !chatOK || !assetOK {
		return false, true, nil
	}
	if src.community && m.community.Valid {
		// V3 supplied its reserved default community on legacy rows with neither ID.
		placeholder := !exists && !row.chat.Valid && !row.asset.Valid && row.community.String == tenant.DefaultCommunityID
		var ok bool
		next.community, proof.community, ok = claimedValue(row.community, m.community, proof.community, sql.NullString{}, confirmed, placeholder)
		if !ok {
			return false, true, nil
		}
		if placeholder {
			// This write explicitly assigns the community from the resolved binding as
			// well as the missing chat IDs, even when it happens to be V3's default.
			proof.community = next.community
		}
	}
	if next == row.channelColumns {
		return false, false, nil
	}

	q := "UPDATE " + src.table + " SET telegram_chat_id=?,managed_chat_id=?"
	args := []any{next.chat, next.asset}
	if src.community {
		q += ",community_id=?"
		args = append(args, next.community)
	}
	if src.table == "summary_watermarks" {
		q += ",updated_at=updated_at"
	}
	q += " WHERE tenant_id=? AND " + src.pk + "=? AND CAST(" + src.ref + " AS BINARY)=? AND telegram_chat_id <=> ? AND managed_chat_id <=> ?"
	args = append(args, original, row.pk, []byte(row.raw), row.chat, row.asset)
	if src.community {
		q += " AND community_id <=> ?"
		args = append(args, row.community)
	}
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return false, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, false, err
	}
	if n != 1 {
		return false, true, nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO channel_backfill_writes(tenant_id,source_table,row_hash,ref_hash,written_chat,written_asset,written_community)
		VALUES(?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE written_chat=?,written_asset=?,written_community=?`, original, src.table, pkHash[:], refHash[:],
		proof.chat, proof.asset, proof.community, proof.chat, proof.asset, proof.community)
	return err == nil, false, err
}
