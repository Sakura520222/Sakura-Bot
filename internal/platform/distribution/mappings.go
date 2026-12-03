// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type Mapping struct {
	ID           string  `json:"id"`
	RuleID       string  `json:"rule_id"`
	SourceID     int64   `json:"source_message_id"`
	TargetID     int64   `json:"target_message_id"`
	Status       string  `json:"status"`
	Reason       string  `json:"reason"`
	Attempts     int     `json:"attempts"`
	Album        string  `json:"album,omitempty"`
	Changed      int64   `json:"source_time"`
	Update       int64   `json:"source_update"`
	SourcePTS    int64   `json:"-"`
	MutationSeq  int64   `json:"-"`
	SourceHash   string  `json:"-"`
	ReviewID     string  `json:"-"`
	Deleted      bool    `json:"deleted"`
	Bot          int64   `json:"-"`
	Due          int64   `json:"-"`
	Lease        string  `json:"-"`
	Desired      Content `json:"-"`
	Applied      Content `json:"-"`
	AppliedHash  string  `json:"-"`
	AppliedAt    int64   `json:"-"`
	MediaPending bool    `json:"-"`
	MediaAsset   string  `json:"-"`
}

const mapFields = "id,rule_id,source_message_id,target_message_id,sync_status,reason_code,attempts,source_grouped_id,source_time,source_update,source_pts,mutation_seq,source_deleted,bot_id,due_at,lease_id,desired_json,applied_json,applied_hash,target_applied_at,media_pending,media_asset,source_hash,review_id"

func scanMap(row scanner) (Mapping, error) {
	var m Mapping
	var d, a string
	err := row.Scan(&m.ID, &m.RuleID, &m.SourceID, &m.TargetID, &m.Status, &m.Reason, &m.Attempts, &m.Album, &m.Changed, &m.Update, &m.SourcePTS, &m.MutationSeq, &m.Deleted, &m.Bot, &m.Due, &m.Lease, &d, &a, &m.AppliedHash, &m.AppliedAt, &m.MediaPending, &m.MediaAsset, &m.SourceHash, &m.ReviewID)
	if err == nil && d != "" {
		err = json.Unmarshal([]byte(d), &m.Desired)
	}
	if err == nil && a != "" {
		err = json.Unmarshal([]byte(a), &m.Applied)
	}
	return m, err
}
func getMapping(ctx context.Context, tx *database.TenantTx, r Rule, msg int64) (Mapping, error) {
	row, err := tx.QueryRowContext(ctx, "SELECT "+mapFields+" FROM forward_message_mappings WHERE tenant_id=? AND rule_id=? AND source_message_id=?", r.Tenant, r.ID, msg)
	if err != nil {
		return Mapping{}, err
	}
	return scanMap(row)
}
func (s *Store) Mappings(ctx context.Context, c, rule string) ([]Mapping, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.scoped.QueryContext(ctx, `WITH RECURSIVE rule_history AS (
 SELECT id FROM forwarding_rules WHERE tenant_id=? AND community_id=? AND id=?
 UNION ALL
 SELECT r.id FROM forwarding_rules r JOIN rule_history h ON r.replaced_by=h.id WHERE r.tenant_id=? AND r.community_id=?
) SELECT `+mapFields+` FROM forward_message_mappings WHERE tenant_id=? AND community_id=?
 AND rule_id IN (SELECT id FROM rule_history) ORDER BY updated_at DESC,id DESC LIMIT 50`, tid, c, rule, tid, c, tid, c)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Mapping{}
	for rows.Next() {
		m, err := scanMap(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
func (s *Store) Retry(ctx context.Context, c, rule, id string) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		r, err := s.locked(ctx, tx, c, rule)
		if err != nil {
			return err
		}
		if !r.Enabled {
			return ErrConflict
		}
		row, err := tx.QueryRowContext(ctx, `SELECT source_grouped_id,target_message_id FROM forward_message_mappings WHERE tenant_id=? AND community_id=? AND rule_id=? AND id=? AND sync_status IN ('failed','blocked') AND reason_code NOT IN ('protected_content','album_already_dispatched','smart_result_unconfirmed','smart_output_invalid')`, tid, c, rule, id)
		if err != nil {
			return err
		}
		var album string
		var target int64
		if err = row.Scan(&album, &target); errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		} else if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE forward_message_mappings SET
 media_pending=CASE WHEN reason_code='external_media_too_large' THEN TRUE ELSE media_pending END,
 sync_status='pending',reason_code='',attempts=0,due_at=0,lease_id=''
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND (id=? OR (?<>'' AND ?=0 AND source_grouped_id=? AND target_message_id=0))
 AND sync_status IN ('failed','blocked') AND reason_code NOT IN ('protected_content','album_already_dispatched','smart_result_unconfirmed','smart_output_invalid','external_media_unsupported','native_edit_unsupported')
 AND (reason_code<>'external_media_too_large' OR (? AND source_deleted=FALSE AND desired_json<>''))`, tid, c, rule, id, album, target, album, r.External != nil && !r.ExternalNative())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			return ErrConflict
		}
		return err
	})
}
func (s *Store) Observe(ctx context.Context, chat tenant.ManagedChat, bot, update int64, c Content, deleted bool) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if tid != chat.TenantID {
		return tenant.ErrCrossTenantAccess
	}
	if !chat.Enabled || chat.ChatType != tenant.ChatTypeChannel || bot <= 0 || c.ID <= 0 {
		return nil
	}
	if deleted || c.Edited && !c.Protected {
		if err = s.observeLiveTarget(ctx, chat, bot, ReconciliationChange{Content: c, Deleted: deleted}); err != nil {
			return err
		}
	}
	rows, err := s.scoped.QueryContext(ctx, `SELECT id FROM forwarding_rules WHERE tenant_id=? AND community_id=? AND source_asset=? AND enabled=TRUE ORDER BY id`, tid, chat.CommunityID, chat.ID)
	if err != nil {
		return err
	}
	var rules []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		rules = append(rules, id)
	}
	rows.Close()
	if err != nil {
		return err
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range rules {
		err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
			r, err := s.locked(ctx, tx, chat.CommunityID, id)
			if errors.Is(err, ErrMissing) {
				return nil
			}
			if err != nil {
				return err
			}
			if !r.Enabled || r.Source != chat.ID || r.SourceChat != chat.TelegramChatID {
				return nil
			}
			return s.observeSource(ctx, tx, r, bot, update, c, deleted)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func advancesMapping(m Mapping, update int64, c Content) bool {
	if c.SourcePTS > 0 && m.SourcePTS >= c.SourcePTS {
		return false
	}
	if c.Changed != m.Changed {
		return c.Changed > m.Changed
	}
	// In a tie, a current Telegram snapshot takes precedence. Webhook IDs
	// and native receipt IDs cannot be compared with a channel PTS.
	return c.SourcePTS > 0 || update > m.Update && (m.SourcePTS == 0 || c.Protected)
}

func rememberSourceSnapshot(ctx context.Context, tx *database.TenantTx, rule Rule, m Mapping, pts int64) error {
	if pts <= m.SourcePTS {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE forward_message_mappings SET source_pts=? WHERE tenant_id=? AND rule_id=? AND id=?`,
		pts, rule.Tenant, rule.ID, m.ID)
	return err
}

func (s *Store) observeSource(ctx context.Context, tx *database.TenantTx, r Rule, bot, update int64, c Content, deleted bool) error {
	m, err := getMapping(ctx, tx, r, c.ID)
	exists := err == nil
	if !exists && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if exists && (m.Deleted || m.Bot != bot || !deleted && !advancesMapping(m, update, c)) {
		return nil
	}
	if !exists && !deleted && c.Published < r.Since {
		return nil
	}
	if exists && m.TargetID > 0 && !deleted && !c.Protected && !r.Edits {
		return nil
	}
	var sourceHash string
	if !deleted && !c.Protected {
		c.FooterAnchor = false
		sourceHash = c.sourceHash()
	}
	if exists && sourceHash != "" && sourceHash == m.SourceHash && c.Changed == m.Changed &&
		(c.SourcePTS > 0 || r.Mode == "smart" || m.ReviewID != "") {
		return rememberSourceSnapshot(ctx, tx, r, m, c.SourcePTS)
	}
	if exists && m.SourceHash == "" && c.SourcePTS > 0 && !deleted && !c.Protected && c.Changed == m.Changed && r.Mode != "smart" {
		if (m.Desired.Kind != "" && m.Desired.hash() == c.hash() && r.sameFilterMetadata(m.Desired, c)) ||
			(m.Status == "sent" && m.Applied.Kind != "" && m.Applied.hash() == c.hash()) {
			return rememberSourceSnapshot(ctx, tx, r, m, c.SourcePTS)
		}
	}
	// Rows predating the source hash fall back to their saved content or
	// charged rewrite for duplicate observations.
	if exists && m.SourceHash == "" && r.Mode == "smart" && !deleted && !c.Protected && c.Changed == m.Changed {
		if m.Desired.Kind != "" && m.Desired.hash() == c.hash() && r.sameFilterMetadata(m.Desired, c) {
			return rememberSourceSnapshot(ctx, tx, r, m, c.SourcePTS)
		}
		if m.Status == "sent" {
			copy := m
			copy.Desired = c
			row, e := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM forward_smart_versions WHERE tenant_id=? AND rule_id=? AND mapping_id=? AND billing_key=? AND state='ready'`, r.Tenant, r.ID, m.ID, smartKey(r, copy))
			if e != nil {
				return e
			}
			var n int
			if e = row.Scan(&n); e != nil {
				return e
			}
			if n > 0 {
				return rememberSourceSnapshot(ctx, tx, r, m, c.SourcePTS)
			}
		}
	}
	if m.Status == reviewWaiting && m.ReviewID != "" {
		if err = s.invalidateReviews(ctx, tx, r, m.ReviewID); err != nil {
			return err
		}
	}
	if r.RequiresReview() && !deleted && !c.Protected && c.Album != "" && (!exists || m.Album != c.Album || m.Status == "rejected") {
		if err = s.invalidateAlbumReview(ctx, tx, r, c.Album); err != nil {
			return err
		}
	}
	state, reason := "pending", ""
	payload := ""
	album := c.Album
	clock, seq, pts := c.Changed, update, c.SourcePTS
	if pts > 0 {
		seq = m.Update
	}
	if deleted {
		clock, seq, pts = m.Changed, m.Update, m.SourcePTS
		album = m.Album
		if m.TargetID == 0 {
			state = "removed"
		} else if r.Delete == "keep" {
			state = "retained"
		}
	} else if c.Protected {
		state, reason = "blocked", "protected_content"
	}
	var mediaPending bool
	var asset string
	if !deleted && !c.Protected {
		if r.External != nil && c.Kind != "text" {
			c.Media.File = ""
			if !r.ExternalNative() {
				switch {
				case ExternalMediaLimit(c.Kind) == 0 || c.Media.Unique == "":
					state, reason = "blocked", "external_media_unsupported"
				case SameSourceMedia(c, m.Applied):
				case m.MediaAsset != "" && m.Desired.Kind == c.Kind && m.Desired.Media.Unique == c.Media.Unique:
					asset = m.MediaAsset
				default:
					mediaPending, reason = true, "external_media_waiting"
				}
			}
		}
		if r.External != nil && c.Album == "" {
			if filtered := (Batch{Rule: r, Items: []Mapping{{Desired: c}}}).FilterSource(); filtered.Status != "" {
				state, reason = filtered.Status, filtered.Code
			}
		}
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		payload = string(raw)
	}
	// A confirmed source deletion resolves a history-only conflict. The
	// delivery guard still verifies the target before applying the rule.
	unresolvedConflict := m.Status == "conflict" && (!deleted || m.Reason != SourceHistoryUnavailable)
	if exists && (m.Status == "sending" || m.Status == "working" || m.Status == "unknown" || unresolvedConflict) {
		state, reason = m.Status, m.Reason
	}
	if state == "unknown" || state == "conflict" {
		mediaPending, asset = false, ""
	}
	now := s.now().UnixMilli()
	due := now
	if album != "" && !deleted && m.TargetID == 0 {
		due += 2000
	}
	if state == "sending" || state == "working" {
		due = m.Due
	}
	if exists {
		if m.TargetID > 0 {
			m.MutationSeq, err = nextForwardingMutationSeq(ctx, tx, r)
			if err != nil {
				return err
			}
		}
		if r.Mode == "smart" && (deleted || c.Protected) {
			if _, err = tx.ExecContext(ctx, `UPDATE forward_smart_versions SET state='withdrawn',output_text='' WHERE tenant_id=? AND rule_id=? AND mapping_id=?`, r.Tenant, r.ID, m.ID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET source_time=?,source_update=?,source_pts=?,mutation_seq=?,source_deleted=?,desired_json=?,source_grouped_id=?,sync_status=?,reason_code=?,due_at=?,attempts=0,updated_at=?,media_pending=?,media_asset=?,source_hash=?,review_id='' WHERE tenant_id=? AND rule_id=? AND id=?`,
			clock, seq, pts, m.MutationSeq, deleted, payload, album, state, reason, due, now, mediaPending, asset, sourceHash, r.Tenant, r.ID, m.ID)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO forward_message_mappings(id,tenant_id,community_id,rule_id,source_chat_id,source_message_id,source_grouped_id,target_chat_id,bot_id,source_time,source_update,source_pts,source_deleted,desired_json,applied_json,sync_status,reason_code,due_at,updated_at,media_pending,media_asset,source_hash)
          VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,'',?,?,?,?,?,?,?)`, database.NewUUIDv7Hex(), r.Tenant, r.Community, r.ID, r.SourceChat, c.ID, album, r.TargetChat, bot, clock, seq, pts, deleted, payload, state, reason, due, now, mediaPending, asset, sourceHash)
	}
	if err == nil && album != "" && state == "pending" && (!exists || r.External != nil && m.TargetID == 0) {
		_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='pending',reason_code='',due_at=?
 WHERE tenant_id=? AND rule_id=? AND source_grouped_id=? AND target_message_id=0 AND source_deleted=FALSE AND sync_status='blocked'
 AND (reason_code='album_incomplete' OR (? AND SUBSTR(reason_code,1,7)='filter_')) AND desired_json<>''`, due, r.Tenant, r.ID, album, r.External != nil)
	}
	return err
}

// EnqueueDeleted consumes authenticated MTProto channel tombstones. They are
// terminal even if an older Bot API update arrives after the deletion.
func (s *Store) EnqueueDeleted(ctx context.Context, chat tenant.ManagedChat, bot int64, ids []int64) error {
	for _, id := range ids {
		if err := s.Observe(ctx, chat, bot, 0, Content{ID: id}, true); err != nil {
			return err
		}
	}
	return nil
}

type Batch struct {
	ReplyTarget       int64
	Rule              Rule
	Items             []Mapping
	Lease             string
	Publish           bool
	OutputTransformed bool
}

func albumMappings(ctx context.Context, tx *database.TenantTx, r Rule, m Mapping) ([]Mapping, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+mapFields+" FROM forward_message_mappings WHERE tenant_id=? AND rule_id=? AND source_grouped_id=? AND bot_id=? ORDER BY source_message_id LIMIT 11", r.Tenant, r.ID, m.Album, m.Bot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []Mapping
	for rows.Next() {
		item, err := scanMap(rows)
		if err != nil {
			return nil, err
		}
		if !item.Deleted {
			items = append(items, item)
		}
	}
	return items, rows.Err()
}

func (s *Store) Claim(ctx context.Context, bot int64) (*Batch, error) {
	return s.claimDelivery(ctx, bot, "", "", false, false)
}

// ClaimOriginal keeps copies collected by the local UserBot on the process
// that can verify its connection. Shared workers still recover expired fences.
func (s *Store) ClaimOriginal(ctx context.Context, bot int64) (*Batch, error) {
	return s.claimOriginal(ctx, bot, false)
}

// ClaimOriginalWithoutMediaRelay reserves ordinary delivery capacity while the
// original workers prepare large attachments under their existing leases.
func (s *Store) ClaimOriginalWithoutMediaRelay(ctx context.Context, bot int64) (*Batch, error) {
	return s.claimOriginal(ctx, bot, true)
}

func (s *Store) claimOriginal(ctx context.Context, bot int64, withoutMediaRelay bool) (*Batch, error) {
	if s.originalUserBot == nil || !s.originalUserBot() {
		return nil, nil
	}
	return s.claimDelivery(ctx, bot, tenant.DefaultTenantID, OriginalUserBotID, false, withoutMediaRelay)
}

func (s *Store) ClaimNative(ctx context.Context, bot int64, collector string) (*Batch, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return nil, err
	}
	if collector == "" || bot <= 0 {
		return nil, ErrRule
	}
	if collector == OriginalUserBotID {
		if tid != tenant.DefaultTenantID {
			return nil, ErrRule
		}
		if s.originalUserBot == nil || !s.originalUserBot() {
			return nil, nil
		}
	}
	return s.claimDelivery(ctx, bot, tid, collector, true, false)
}

const nativePublicationSQL = `(r.external_source IS NOT NULL AND r.mode='native' AND m.target_message_id=0 AND m.source_deleted=FALSE)`

// Initial publications retain source-message order. Edits and deletions of
// existing targets use the order in which their source changes were accepted.
func deliveryReadySQL(mapping, clock string) string {
	return strings.ReplaceAll(`
 AND @mapping.sync_status IN ('pending','working','sending') AND @mapping.due_at<=`+clock+`
 AND (@mapping.sync_status='sending' OR (@mapping.media_pending=FALSE AND (@mapping.target_message_id>0 OR @mapping.source_grouped_id='' OR NOT EXISTS (
   SELECT 1 FROM forward_message_mappings album WHERE album.tenant_id=@mapping.tenant_id AND album.rule_id=@mapping.rule_id AND album.bot_id=@mapping.bot_id
    AND album.source_grouped_id=@mapping.source_grouped_id AND album.media_pending=TRUE AND album.sync_status IN ('pending','working')))))
 AND (@mapping.sync_status='sending' OR @mapping.target_message_id>0 OR @mapping.source_deleted=TRUE OR NOT EXISTS (
   SELECT 1 FROM forward_reconciliation f WHERE f.tenant_id=@mapping.tenant_id AND f.rule_id=@mapping.rule_id AND f.bot_id=@mapping.bot_id AND f.side='source' AND (f.status='catching_up' OR f.backfill_pts>0)))
 AND (@mapping.sync_status='sending' OR NOT EXISTS (
   SELECT 1 FROM forward_message_mappings prev WHERE prev.tenant_id=@mapping.tenant_id AND prev.rule_id=@mapping.rule_id AND prev.bot_id=@mapping.bot_id
   AND prev.sync_status IN ('pending','working','sending') AND (
    (@mapping.target_message_id=0 AND prev.target_message_id=0 AND prev.source_message_id<@mapping.source_message_id
     AND (@mapping.source_grouped_id='' OR prev.source_grouped_id<>@mapping.source_grouped_id))
    OR (@mapping.target_message_id>0 AND prev.target_message_id>0 AND
     (prev.mutation_seq<@mapping.mutation_seq OR (prev.mutation_seq=@mapping.mutation_seq AND prev.source_message_id<@mapping.source_message_id))))))`, "@mapping.", mapping+".")
}

func deliveryTargetIdleSQL(clock string) string {
	return ` AND (m.sync_status='sending' OR NOT EXISTS (
   SELECT 1 FROM forward_message_mappings active WHERE active.tenant_id=m.tenant_id AND active.community_id=m.community_id
    AND active.bot_id=m.bot_id AND active.target_chat_id=m.target_chat_id
    AND active.sync_status IN ('working','sending') AND active.due_at>` + clock + `))`
}

// All transports use the same due item for a destination. Future retries and
// paused or incomplete work do not take the head away from another rule.
func deliveryTargetHeadSQL(clock string) string {
	return ` AND NOT EXISTS (
 SELECT 1 FROM forward_message_mappings head
 JOIN forwarding_rules r ON r.tenant_id=head.tenant_id AND r.community_id=head.community_id AND r.id=head.rule_id` + sourceJoins + `
 JOIN managed_chats dst ON dst.tenant_id=r.tenant_id AND dst.community_id=r.community_id AND dst.id=r.target_asset AND dst.enabled=TRUE AND dst.chat_type='channel'
 WHERE head.tenant_id=m.tenant_id AND head.community_id=m.community_id AND head.bot_id=m.bot_id AND head.target_chat_id=m.target_chat_id
   AND (head.due_at<m.due_at OR (head.due_at=m.due_at AND head.id<m.id))
   AND (r.enabled=TRUE OR head.sync_status='sending') AND ` + usableSource + deliveryReadySQL("head", clock) + ")"
}

// NativeWorkerDue is used inside the UserBot account scheduler (account alias a).
func NativeWorkerDue(bot int64, clock string) string {
	return ` OR EXISTS (
 SELECT 1 FROM forward_message_mappings m
 JOIN forwarding_rules r ON r.tenant_id=m.tenant_id AND r.community_id=m.community_id AND r.id=m.rule_id` + sourceJoins + `
 JOIN managed_chats dst ON dst.tenant_id=r.tenant_id AND dst.community_id=r.community_id AND dst.id=r.target_asset AND dst.enabled=TRUE AND dst.chat_type='channel'
 WHERE m.tenant_id=a.tenant_id AND r.source_userbot=a.id AND r.enabled=TRUE AND ` + usableSource + ` AND ` + nativePublicationSQL + `
   AND m.bot_id=` + strconv.FormatInt(bot, 10) + ` AND m.sync_status<>'sending'` + deliveryReadySQL("m", clock) + deliveryTargetIdleSQL(clock) + deliveryTargetHeadSQL(clock) + ")"
}

type deliveryCandidate struct {
	tenant, community, rule string
	message                 int64
}

func (s *Store) claimDelivery(ctx context.Context, bot int64, tenantID, collector string, native, withoutMediaRelay bool) (*Batch, error) {
	now := s.now().UnixMilli()
	selector := "(m.sync_status='sending' OR (COALESCE(r.source_userbot,'')<>? AND NOT " + nativePublicationSQL + "))"
	args := []any{bot, now, OriginalUserBotID}
	if collector != "" {
		selector = "m.tenant_id=? AND r.source_userbot=?"
		args = []any{bot, now, tenantID, collector}
		if collector == OriginalUserBotID {
			selector += " AND r.community_id=?"
			args = append(args, tenant.DefaultCommunityID)
		}
		if native {
			selector += " AND " + nativePublicationSQL
		} else {
			selector += " AND NOT " + nativePublicationSQL
		}
	}
	args = append(args, now, now)
	// Platform routing only selects IDs. Content and both assets are then locked at tenant scope.
	routing := ` FROM forward_message_mappings m JOIN forwarding_rules r ON r.id=m.rule_id AND r.tenant_id=m.tenant_id AND r.community_id=m.community_id
      JOIN tenants tn ON tn.id=r.tenant_id AND tn.status='active'` + sourceJoins + `
      JOIN managed_chats dst ON dst.id=r.target_asset AND dst.tenant_id=r.tenant_id AND dst.community_id=r.community_id AND dst.enabled=TRUE AND dst.chat_type='channel'
	  WHERE ` + usableSource + ` AND m.bot_id=? AND (r.enabled=TRUE OR m.sync_status='sending')` + deliveryReadySQL("m", "?") + `
	  AND (` + selector + `)` + deliveryTargetIdleSQL("?") + deliveryTargetHeadSQL("?")
	const fields = "m.tenant_id,m.community_id,m.rule_id,m.source_message_id"
	if !withoutMediaRelay {
		var next deliveryCandidate
		err := s.db.Raw().QueryRowContext(ctx, "SELECT "+fields+routing+` ORDER BY m.due_at,m.id LIMIT 1`, args...).Scan(&next.tenant, &next.community, &next.rule, &next.message)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return s.claimDeliveryCandidate(ctx, next, bot, now, collector, native, false)
	}

	// Inspect only the first eligible batch for each destination. A relay at
	// the head keeps later work for that destination in the original workers.
	rows, err := s.db.Raw().QueryContext(ctx, "SELECT "+fields+routing+` ORDER BY m.due_at,m.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []deliveryCandidate
	for rows.Next() {
		var next deliveryCandidate
		if err := rows.Scan(&next.tenant, &next.community, &next.rule, &next.message); err != nil {
			return nil, err
		}
		candidates = append(candidates, next)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, next := range candidates {
		batch, err := s.claimDeliveryCandidate(ctx, next, bot, now, collector, native, true)
		if batch != nil || err != nil {
			return batch, err
		}
	}
	return nil, nil
}

func (s *Store) claimDeliveryCandidate(ctx context.Context, next deliveryCandidate, bot, now int64, collector string, native, withoutMediaRelay bool) (*Batch, error) {
	tid, community, id, msg := next.tenant, next.community, next.rule, next.message
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid, CommunityID: community})
	var batch *Batch
	err := s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		r, err := s.lockedForDelivery(ctx, tx, community, id)
		if errors.Is(err, ErrMissing) {
			return nil
		}
		if err != nil {
			return err
		}
		// The destination row is locked above. A competing rule may
		// have claimed it after the routing query, so recheck under that lock.
		row, err := tx.QueryRowContext(ctx, "SELECT "+mapFields+` FROM forward_message_mappings m
 WHERE m.tenant_id=? AND m.rule_id=? AND m.source_message_id=?`+
			deliveryReadySQL("m", "?")+deliveryTargetIdleSQL("?")+deliveryTargetHeadSQL("?")+s.lockSuffix(), tid, id, msg, now, now, now)
		if err != nil {
			return err
		}
		m, err := scanMap(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if m.Status == "sending" {
			_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='unknown',reason_code='unconfirmed_send',lease_id='' WHERE tenant_id=? AND rule_id=? AND lease_id=? AND sync_status='sending'`, tid, id, m.Lease)
			return err
		}
		if !r.Enabled || m.MediaPending || (m.Status != "pending" && m.Status != "working") {
			return nil
		}
		b := Batch{Rule: r, Lease: database.NewUUIDv7Hex(), Items: []Mapping{m}, Publish: m.TargetID == 0 && !m.Deleted}
		if native != (b.Publish && r.ExternalNative()) {
			return nil
		}
		if collector == "" && r.External != nil && r.External.UserBot == OriginalUserBotID {
			return nil
		}
		if collector != "" && (r.External == nil || r.External.UserBot != collector) {
			return nil
		}
		if b.Publish {
			paging, err := s.reconciliationPaging(ctx, tx, r, bot)
			if err != nil || paging {
				return err
			}
		}
		if b.Publish && m.Album != "" {
			b.Items, err = albumMappings(ctx, tx, r, m)
			if err != nil {
				return err
			}
			var latest int64
			var problem string
			var waiting bool
			for _, item := range b.Items {
				if item.TargetID != 0 || item.Status == "unknown" || item.Status == "sending" {
					problem = "album_already_dispatched"
				} else if item.Desired.Kind == "" {
					problem = "album_unavailable"
				}
				if item.Status != "pending" && item.Status != "working" {
					problem = "album_incomplete"
				}
				waiting = waiting || item.MediaPending && (item.Status == "pending" || item.Status == "working")
				if item.Due > latest {
					latest = item.Due
				}
			}
			if waiting {
				return nil
			}
			if latest > now && problem == "" {
				_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET due_at=? WHERE tenant_id=? AND id=?`, latest, tid, m.ID)
				return err
			}
			if len(b.Items) < 2 || len(b.Items) > 10 {
				problem = "album_incomplete"
			}
			if problem != "" {
				_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='blocked',reason_code=?,lease_id='' WHERE tenant_id=? AND rule_id=? AND source_grouped_id=? AND sync_status IN ('pending','working')`, problem, tid, id, m.Album)
				return err
			}
		}
		usesMediaRelay := b.UsesOriginalMediaRelay()
		if withoutMediaRelay && usesMediaRelay {
			return nil
		}
		leaseDuration := time.Minute
		if r.Mode == "smart" || usesMediaRelay {
			leaseDuration = 4 * time.Minute
		}
		for _, item := range b.Items {
			_, err = tx.ExecContext(ctx, `UPDATE forward_message_mappings SET sync_status='working',lease_id=?,due_at=? WHERE tenant_id=? AND rule_id=? AND id=?`, b.Lease, now+leaseDuration.Milliseconds(), tid, id, item.ID)
			if err != nil {
				return err
			}
		}
		if b.Publish && m.Album == "" && r.Mode != "native" && m.Desired.ReplyTo > 0 {
			reply, err := getMapping(ctx, tx, r, m.Desired.ReplyTo)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil && reply.Status != "removed" {
				b.ReplyTarget = reply.TargetID
			}
		}
		batch = &b
		return nil
	})
	return batch, err
}
