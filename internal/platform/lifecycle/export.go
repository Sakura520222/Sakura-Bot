// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package lifecycle

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/configstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// Only explicitly reviewed columns are exportable. In particular, no credential,
// password, hash, token, session, webhook URL, internal queue payload or ciphertext
// can be introduced by adding a column to a table.
var hexID = regexp.MustCompile("^[0-9a-f]{32}$")
var exportFields = map[string]string{
	"guard_subject_blocks":    "user_id source_chat_id case_id reviewer_actor first_seen_at last_seen_at status",
	"guard_chat_exemptions":   "chat_id user_id reviewer_actor created_at",
	"guard_appeal_drafts":     "community_id actor_id appeal_id mode updated_at",
	"guard_verifier_presence": "username bot_id seen_at",
	"assistant_group_grants":  "community_id group_asset source_asset alias_name audience ask_enabled summary_enabled price_version updated_at",
	"tenants":                 "id slug name status default_locale timezone created_at updated_at",
	"communities":             "id slug name locale telegram_admin_sync_policy created_at updated_at",
	"managed_chats":           "id community_id telegram_chat_id chat_type title username enabled verified_at created_at",

	"managed_chat_takeover_requests": "id community_id actor_id telegram_chat_id title created_at_ms",
	"managed_chat_takeover_notices":  "request_id community_id telegram_chat_id title created_at_ms",

	"tenant_members": "user_id role status created_at", "team_community_grants": "user_id community_id role",
	"tenant_configs": "namespace version payload updated_at", "summary_watermarks": "channel_id watermark updated_at",
	"summaries":   "id channel_id channel_name summary summary_text content message_count start_time end_time created_at ai_model summary_type keywords topics",
	"wiki_spaces": "id community_id slug name enabled deleted version current_publication public_current", "wiki_pages": "id channel_id title slug kind topic updated_at",
	"wiki_publication_policies": "community_id space_id asset_id version enabled public_allowed authorized_by",
	"wiki_space_readers":        "community_id space_id user_id",
	"wiki_space_slugs":          "community_id space_id slug retired",
	"wiki_space_domains":        "community_id space_id hostname verified_at",
	"wiki_space_revisions":      "id community_id space_id slug title markdown links_json state author_id reviewer_id created_ms",
	"wiki_space_evidence":       "community_id space_id revision_id ordinal asset_id message_id source_revision grant_version source_epoch excerpt",
	"wiki_space_graph_items":    "community_id space_id revision_id ordinal evidence_ordinal kind label target_slug event_date",
	"wiki_space_publications":   "id community_id space_id previous_id action created_ms actor_id",
	"wiki_space_manifest":       "community_id space_id publication_id slug revision_id",
	"wiki_page_revisions":       "id channel_id page_id title document content markdown search_text approved rejected created_at", "wiki_revisions": "id page_id content markdown created_at",
	"tenant_userbots":            "id owner_id telegram_user_id state generation consented_ms",
	"private_knowledge_archives": "community_id managed_chat_id enabled enabled_since revision", "private_knowledge_sources": "community_id managed_chat_id telegram_message_id published_at deleted content revision",
	"private_channel_ai_settings": "community_id managed_chat_id enabled model billing_mode", "private_archive_indexes": "id community_id managed_chat_id model_id dimension cursor_revision",
	"shared_knowledge_grants": "id community_id managed_chat_id public_name state updated_at", "managed_guard_policies": "community_id managed_chat_id revision mode rules_json",
	"managed_guard_cases": "id community_id managed_chat_id message_id rule_id target evidence status reviewed updated_at", "managed_guard_audit": "id community_id managed_chat_id actor event case_id policy_revision occurred_at",

	"managed_guard_appeals":        "id community_id managed_chat_id user_id ban_until status revision evidence_json decision_reason opened_at updated_at",
	"managed_guard_appeal_reviews": "id community_id managed_chat_id appeal_id actor_id telegram_actor revision action reason status result_code created_at updated_at",

	"managed_guard_reports":    "community_id asset_id command_id target_id reporter_id created_at",
	"workflow_signals":         "community_id asset_id kind sample created_at",
	"external_source_chats":    "id community_id telegram_chat_id username source_ref title",
	"forwarding_rules":         "id community_id source_asset external_source source_userbot source_edge target_asset mode sync_edits delete_policy enabled revision filters_json",
	"forward_message_mappings": "rule_id source_chat_id source_message_id target_chat_id target_message_id source_time sync_status reason_code",
	"scheduled_publications":   "id community_id managed_chat_id actor_id markdown publish_at state revision telegram_message_id result_code updated_at",
	"forward_delivery_reviews": "id community_id rule_id rule_revision state reviewer_id created_at decided_at",
	"tenant_subscriptions":     "plan_code status current_period_start current_period_end grace_until",
	"billing_accounts":         "available_balance_micros reserved_exposure_micros credit_limit_micros credit_tier updated_at",
	"qa_tenant_usage":          "community_id user_id query_date usage_count last_reset",
	"qa_tenant_days":           "community_id billing_day messages",
	"qa_tenant_points":         "community_id user_id units",
	"qa_tenant_checkins":       "community_id user_id billing_day units",
	"qa_tenant_points_ledger":  "community_id id user_id units reason created_at",
	"qa_tenant_reservations":   "community_id id user_id query_date source state units turn_id created_at",
	"usage_ledger":             "public_id entry_type amount_micros balance_after_micros created_at",
	"ai_usage_records":         "public_id community_id feature_code billing_mode provider model input_tokens output_tokens total_cost_micros settlement_status created_at",
	"payment_orders":           "id provider amount_micros currency credits_micros status created_at updated_at",
	"business_roles":           "id name permissions enabled version",
	"business_role_grants":     "id role_id user_id community_id expires_at_ms enabled version",
	"business_role_audit":      "id actor_id action role_id grant_id subject_id community_id details at_ms",
	"team_audit_events":        "id actor_id action target_id created_at", "media_objects": "id name content_type size_bytes module created_ms",
	"audit_events": "event_id actor_id action target_id success created_at",
	"workflows":    "id community_id name enabled current_version", "workflow_runs": "id workflow_id version state created_at updated_at",
	"tenant_custom_bots": "id bot_id username name enabled created_at", "tenant_api_keys": "id name scopes created_at expires_at revoked_at",
	"outgoing_webhooks": "id name enabled events created_at", "agent_policies": "id name community_id enabled revision", "agent_runs": "id state created_at",
	"agent_events": "id action created_at", "agent_drafts": "id community_id title content created_at",
	"break_glass_tickets":   "id community_id asset_id resource_kind message_id operator_id reason created_at expires_at",
	"break_glass_decisions": "ticket_id state approved_by resource_revision decided_at",
	"wiki_space_builds":     "id community_id space_id slug title state reason revision_id created_at updated_at",

	"billing_plan_purchases":    "order_id plan_code months monthly_grant_micros grace_days starts_at ends_at next_grant_at grants_posted",
	"billing_payment_movements": "id order_id revision kind amount_micros wallet_change created_at",
}
var safeConfigFields = map[string]bool{"enabled": true, "locale": true, "language": true, "timezone": true, "model": true, "temperature": true, "interval": true, "max_workers": true, "retention_days": true, "message_filter": true, "summary_type": true, "visibility": true, "mode": true}

func filteredConfig(namespace string, raw []byte) any {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return map[string]any{}
	}
	out := map[string]any{}
	for key, v := range obj {
		if safeConfigFields[key] {
			switch v.(type) {
			case bool, float64, string:
				out[key] = v
			}
		}
	}
	// The imported forwarding domain wraps these two legacy boolean settings.
	// It can also contain free-form rules and credentials, so project only the flags.
	if namespace == configstore.NamespaceLegacyConfig || namespace == configstore.NamespaceForwarding {
		if forwarding, ok := obj["forwarding"].(map[string]any); ok {
			flags := map[string]bool{}
			for _, name := range []string{"enabled", "show_default_footer"} {
				if flag, ok := forwarding[name].(bool); ok {
					flags[name] = flag
				}
			}
			if len(flags) > 0 {
				out["forwarding"] = flags
			}
		}
	}
	return out
}

const partSize = 2 << 20

func module(id string) string          { return "export-" + id }
func partKey(gen string, n int) string { return fmt.Sprintf("%s-%08d", gen, n) }

type partsWriter struct {
	ctx     context.Context
	s       *Service
	id, gen string
	buf     bytes.Buffer
	count   int
	size    int64
}

func (w *partsWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		if err := w.ctx.Err(); err != nil {
			return total - len(p), err
		}
		n := min(len(p), partSize-w.buf.Len())
		w.buf.Write(p[:n])
		w.size += int64(n)
		p = p[n:]
		if w.buf.Len() == partSize {
			if err := w.flush(); err != nil {
				return total - len(p), err
			}
		}
	}
	return total, nil
}
func (w *partsWriter) flush() error {
	if w.buf.Len() == 0 {
		return nil
	}
	_, err := w.s.objects.Put(w.ctx, module(w.id), partKey(w.gen, w.count), w.buf.Bytes(), "application/octet-stream")
	if err != nil {
		return err
	}
	w.count++
	w.buf.Reset()
	return nil
}

func (s *Service) build(ctx context.Context, tid, id, gen string) (parts int, size int64, err error) {
	cat, err := s.catalog(ctx)
	if err != nil {
		return 0, 0, err
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if s.dialect == database.DialectMySQL {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	var status string
	if err = tx.QueryRowContext(ctx, "SELECT status FROM tenants WHERE id=?", tid).Scan(&status); err != nil {
		return 0, 0, err
	}
	if status != "active" && status != "cooling" {
		return 0, 0, ErrState
	}
	w := &partsWriter{ctx: ctx, s: s, id: id, gen: gen}
	z := zip.NewWriter(w)
	counts := map[string]int64{}
	for table, fields := range exportFields {
		wikiThroughChannel := (table == "wiki_pages" || table == "wiki_page_revisions") && cat[table]["channel_id"] && cat["wiki_channels"]["tenant_id"]
		if table != "tenants" && !cat[table]["tenant_id"] && !wikiThroughChannel {
			continue
		}
		var selected []string
		var names []string
		for _, col := range strings.Fields(fields) {
			if cat[table][col] {
				selected = append(selected, ident(col))
				names = append(names, col)
			}
		}
		if len(names) == 0 {
			continue
		}
		where := "tenant_id"
		if table == "tenants" {
			where = "id"
		}
		predicate := where + "=?"
		if wikiThroughChannel && !cat[table]["tenant_id"] {
			predicate = "channel_id IN (SELECT id FROM wiki_channels WHERE tenant_id=?)"
			if table == "wiki_page_revisions" {
				predicate += " AND EXISTS (SELECT 1 FROM wiki_pages p WHERE p.id=wiki_page_revisions.page_id AND p.channel_id=wiki_page_revisions.channel_id)"
			}
		}
		switch table {
		case "audit_events":
			predicate += " AND scope='tenant'"
		case "billing_plan_purchases", "billing_payment_movements":
			predicate += " AND EXISTS (SELECT 1 FROM payment_orders p WHERE p.id=" + ident(table) + ".order_id AND p.tenant_id=" + ident(table) + ".tenant_id)"
		}
		query := "SELECT " + strings.Join(selected, ",") + " FROM " + ident(table) + " WHERE " + predicate
		args := []any{tid}
		if table == "workflow_runs" && cat["workflow_event_archive"]["tenant_id"] {
			query += " UNION ALL SELECT " + strings.Join(selected, ",") + " FROM workflow_event_archive WHERE tenant_id=?"
			args = append(args, tid)
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return 0, 0, err
		}
		file, err := z.Create("data/" + table + ".ndjson")
		if err != nil {
			rows.Close()
			return 0, 0, err
		}
		enc := json.NewEncoder(file)
		for rows.Next() {
			vals := make([]any, len(names))
			ptrs := make([]any, len(names))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err = rows.Scan(ptrs...); err != nil {
				break
			}
			item := map[string]any{}
			for i, v := range vals {
				if b, ok := v.([]byte); ok {
					v = string(b)
				}
				if names[i] == "document" && table == "wiki_page_revisions" {
					if raw, ok := v.(string); ok && json.Valid([]byte(raw)) {
						v = json.RawMessage(raw)
					}
				}
				item[names[i]] = v
			}
			if table == "tenant_configs" {
				if raw, ok := item["payload"].(string); ok {
					namespace, _ := item["namespace"].(string)
					item["payload"] = filteredConfig(namespace, []byte(raw))
				}
			}
			if err = enc.Encode(item); err != nil {
				break
			}
			counts[table]++
		}
		rows.Close()
		if err != nil {
			return 0, 0, err
		}
		if err = rows.Err(); err != nil {
			return 0, 0, err
		}
	}
	if cat["media_objects"]["backend"] {
		rows, err := tx.QueryContext(ctx, `SELECT id,module,object_id,backend,digest,size_bytes FROM media_objects WHERE tenant_id=? AND status='ready'`, tid)
		if err != nil {
			return 0, 0, err
		}
		for rows.Next() {
			var asset, mod, key, backend, digest string
			var n int64
			if err = rows.Scan(&asset, &mod, &key, &backend, &digest, &n); err != nil {
				break
			}
			if !hexID.MatchString(asset) || backend != s.objectID {
				err = ErrUnavailable
				break
			}
			var b []byte
			b, err = s.objects.Get(ctx, mod, key)
			if err != nil {
				break
			}
			sum := sha256.Sum256(b)
			if int64(len(b)) != n || hex.EncodeToString(sum[:]) != digest {
				err = ErrUnavailable
				break
			}
			var f io.Writer
			f, err = z.Create("media/" + asset)
			if err == nil {
				_, err = f.Write(b)
			}
			if err != nil {
				break
			}
			counts["media_files"]++
		}
		rows.Close()
		if err != nil {
			return 0, 0, err
		}
		if err = rows.Err(); err != nil {
			return 0, 0, err
		}
	}
	f, err := z.Create("manifest.json")
	if err != nil {
		return 0, 0, err
	}
	if err = json.NewEncoder(f).Encode(map[string]any{"format": "sakura-tenant-export-v1", "tenant_id": tid, "created_at": s.now().UTC(), "row_counts": counts, "tables": "tenant-scoped data only; credential material and privileged internal records are excluded"}); err != nil {
		return 0, 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}
	if err = z.Close(); err != nil {
		return 0, 0, err
	}
	if err = w.flush(); err != nil {
		return 0, 0, err
	}
	return w.count, w.size, nil
}
func (s *Service) stepExport(ctx context.Context) (bool, error) {
	work, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	now := s.now().Unix()
	var tid, id, state, backend, previousGeneration string
	var expires int64
	err := s.db.QueryRowContext(work, `SELECT e.tenant_id,e.id,e.state,e.backend,e.expires_at,e.generation FROM tenant_exports e JOIN tenants t ON t.id=e.tenant_id AND t.status IN ('active','cooling')
	 WHERE e.due_at<=? AND (e.state IN ('queued','building','expiring') OR e.expires_at<=?) ORDER BY e.due_at,e.created_at LIMIT 1`, now, now).Scan(&tid, &id, &state, &backend, &expires, &previousGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	gen := database.NewUUIDv7Hex()
	claimedState, retryState := "building", "queued"
	if expires <= now || state == "expiring" {
		claimedState, retryState = "expiring", "expiring"
	}
	tx, err := s.beginWork(work)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// The cooling transition locks the same tenant before looking for building
	// exports. A stale candidate cannot start writing after erasure begins.
	var status string
	err = tx.QueryRowContext(work, "SELECT status FROM tenants WHERE id=?"+s.lock(), tid).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status != "active" && status != "cooling" {
		return false, nil
	}
	res, err := tx.ExecContext(work, `UPDATE tenant_exports SET state=?,generation=?,due_at=? WHERE tenant_id=? AND id=? AND state=? AND generation=? AND due_at<=?`,
		claimedState, gen, now+int64(jobLease/time.Second), tid, id, state, previousGeneration, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if n != 1 || err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	work = tenant.WithContext(work, tenant.Context{TenantID: tid})
	switch {
	case backend != s.objectID || s.objects == nil:
		err = ErrUnavailable
	case claimedState == "expiring" || previousGeneration != "":
		// The lease owns this export's private module. Remove abandoned parts
		// before a retry can write a new generation, including after a crash.
		eraser, ok := s.objects.(storage.ModuleEraser)
		if !ok {
			err = ErrUnavailable
			break
		}
		var done bool
		done, err = eraser.PurgeModule(work, module(id))
		if err != nil {
			break
		}
		if !done {
			_, err = s.db.ExecContext(ctx, `UPDATE tenant_exports SET state=?,due_at=? WHERE tenant_id=? AND id=? AND generation=? AND state=?`,
				retryState, s.now().Unix(), tid, id, gen, claimedState)
			return true, err
		}
		if claimedState == "expiring" {
			_, err = s.db.ExecContext(ctx, `DELETE FROM tenant_exports WHERE tenant_id=? AND id=? AND generation=? AND state=?`, tid, id, gen, claimedState)
			return true, err
		}
	}
	var count int
	var size int64
	if err == nil {
		count, size, err = s.build(work, tid, id, gen)
	}
	if err != nil {
		_, record := s.db.ExecContext(ctx, `UPDATE tenant_exports SET state=?,due_at=?,reason_code=? WHERE tenant_id=? AND id=? AND generation=? AND state=?`,
			retryState, s.now().Add(time.Minute).Unix(), errorCode(err), tid, id, gen, claimedState)
		return true, errors.Join(err, record)
	}
	_, err = s.db.ExecContext(ctx, `UPDATE tenant_exports SET state='ready',parts=?,byte_count=?,due_at=expires_at,reason_code='' WHERE tenant_id=? AND id=? AND generation=? AND state='building'`, count, size, tid, id, gen)
	return true, err
}

type Download struct {
	Size   int64
	stream func(io.Writer) error
}

type downloadState struct {
	generation, backend string
	parts, size         int64
}

func (d Download) Stream(w io.Writer) error { return d.stream(w) }

func (s *Service) Download(ctx context.Context, id, ticket string) (Download, error) {
	return s.download(ctx, id, ticket, "")
}

// DownloadForSession rechecks the console session as well as export ownership
// for the lifetime of the response.
func (s *Service) DownloadForSession(ctx context.Context, id, ticket, sessionID string) (Download, error) {
	if sessionID == "" {
		return Download{}, ErrDenied
	}
	return s.download(ctx, id, ticket, sessionID)
}

func (s *Service) download(ctx context.Context, id, ticket, sessionID string) (Download, error) {
	if !hexID.MatchString(id) || len(ticket) != 43 {
		return Download{}, ErrMissing
	}
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return Download{}, err
	}
	digest := tokenDigest(ticket)
	expected, err := s.readDownloadState(ctx, tc, id, digest, sessionID)
	if err != nil {
		return Download{}, err
	}
	if expected.backend != s.objectID || s.objects == nil || expected.size <= 0 ||
		expected.parts != (expected.size-1)/partSize+1 {
		return Download{}, ErrUnavailable
	}
	validate := func() error {
		current, err := s.readDownloadState(ctx, tc, id, digest, sessionID)
		if err != nil {
			return err
		}
		if current != expected {
			return ErrMissing
		}
		return nil
	}
	return Download{Size: expected.size, stream: func(w io.Writer) error {
		for i := int64(0); i < expected.parts; i++ {
			if err := validate(); err != nil {
				return err
			}
			b, err := s.objects.Get(ctx, module(id), partKey(expected.generation, int(i)))
			if err != nil {
				return err
			}
			if int64(len(b)) != min(int64(partSize), expected.size-i*partSize) {
				return ErrUnavailable
			}
			if err := validate(); err != nil {
				return err
			}
			n, err := w.Write(b)
			if err != nil {
				return err
			}
			if n != len(b) {
				return io.ErrShortWrite
			}
		}
		return nil
	}}, nil
}

func (s *Service) readDownloadState(ctx context.Context, tc tenant.Context, id, digest, sessionID string) (downloadState, error) {
	now := s.now()
	query := `SELECT t.status,m.role,e.generation,e.backend,e.parts,e.byte_count
		FROM tenants t JOIN tenant_members m ON m.tenant_id=t.id AND m.user_id=? AND m.status='active'
		LEFT JOIN tenant_exports e ON e.tenant_id=t.id AND e.id=? AND e.state='ready'
		  AND e.ticket_hash=? AND e.ticket_until>? AND e.expires_at>?
		WHERE t.id=?`
	args := []any{tc.ActorID, id, digest, now.Unix(), now.Unix(), tc.TenantID}
	if sessionID != "" {
		query += ` AND EXISTS(SELECT 1 FROM auth_sessions a
			JOIN platform_users u ON u.id=a.user_id AND u.status='active'
			WHERE a.tenant_id=t.id AND a.user_id=m.user_id AND a.id=? AND a.revoked_at IS NULL AND a.access_until>?)`
		args = append(args, sessionID, now.UTC().Format("2006-01-02 15:04:05.000000"))
	}
	var status, role string
	var generation, backend sql.NullString
	var parts, size sql.NullInt64
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&status, &role, &generation, &backend, &parts, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return downloadState{}, ErrDenied
	}
	if err != nil {
		return downloadState{}, err
	}
	if role != tenant.RoleTenantOwner {
		return downloadState{}, ErrDenied
	}
	if status != "active" && status != "cooling" {
		return downloadState{}, ErrState
	}
	if !generation.Valid || !backend.Valid || !parts.Valid || !size.Valid {
		return downloadState{}, ErrMissing
	}
	return downloadState{
		generation: generation.String,
		backend:    backend.String,
		parts:      parts.Int64,
		size:       size.Int64,
	}, nil
}
