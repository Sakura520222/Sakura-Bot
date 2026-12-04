// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package lifecycle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type eraseJob struct{ tid, receipt, phase, lease, objects, vectors string }

const eraseSQLBatchSize = 256
const takeoverEraseOrder = "community_id,actor_id,created_at_ms,id"

func (s *Service) Step(ctx context.Context) (bool, error) {
	done, err := s.stepErase(ctx)
	if done || err != nil {
		return done, err
	}
	return s.stepExport(ctx)
}
func (s *Service) stepErase(ctx context.Context) (bool, error) {
	work, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	j, ok, err := s.claimErase(work)
	if err != nil || !ok {
		return false, err
	}
	err = s.erasePhase(tenant.WithContext(work, tenant.Context{TenantID: j.tid}), j)
	if err != nil {
		_, saveErr := s.db.ExecContext(ctx, `UPDATE tenant_erasure_jobs SET reason_code=?,lease_id='',due_at=? WHERE tenant_id=? AND receipt=? AND lease_id=?`, errorCode(err), s.now().Add(time.Minute).Unix(), j.tid, j.receipt, j.lease)
		return true, errors.Join(err, saveErr)
	}
	return true, nil
}

func (s *Service) claimErase(ctx context.Context) (eraseJob, bool, error) {
	var j eraseJob
	tx, err := s.beginWork(ctx)
	if err != nil {
		return j, false, err
	}
	defer tx.Rollback()
	now := s.now().Unix()
	query := `SELECT tenant_id,receipt,phase,object_backend,vector_backend FROM tenant_erasure_jobs
		WHERE due_at<=? AND tenant_id<>? ORDER BY due_at,tenant_id LIMIT 1`
	if s.dialect == database.DialectMySQL {
		query += " FOR UPDATE SKIP LOCKED"
	}
	// The discovery transaction releases the row lock as soon as the lease is durable.
	err = tx.QueryRowContext(ctx, query, now, tenant.DefaultTenantID).Scan(&j.tid, &j.receipt, &j.phase, &j.objects, &j.vectors)
	if errors.Is(err, sql.ErrNoRows) {
		return j, false, nil
	}
	if err != nil {
		return j, false, err
	}
	j.lease = database.NewUUIDv7Hex()
	res, err := tx.ExecContext(ctx, `UPDATE tenant_erasure_jobs SET lease_id=?,due_at=? WHERE tenant_id=? AND receipt=? AND phase=? AND due_at<=?`, j.lease, now+int64(jobLease/time.Second), j.tid, j.receipt, j.phase, now)
	if err != nil {
		return j, false, err
	}
	n, err := res.RowsAffected()
	if n != 1 || err != nil {
		return j, false, err
	}
	if err = tx.Commit(); err != nil {
		return j, false, err
	}
	return j, true, nil
}

func (s *Service) currentErasure(ctx context.Context, q queryer, j eraseJob, lock string) (bool, error) {
	var status, phase string
	if err := q.QueryRowContext(ctx, "SELECT status FROM tenants WHERE id=?"+lock, j.tid).Scan(&status); err != nil {
		return false, err
	}
	now := s.now().Unix()
	err := q.QueryRowContext(ctx, `SELECT phase FROM tenant_erasure_jobs
		WHERE tenant_id=? AND receipt=? AND lease_id=? AND deadline<=? AND due_at>?`+lock,
		j.tid, j.receipt, j.lease, now, now).Scan(&phase)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if phase != j.phase || (phase == "cooling" && status != "cooling") || (phase != "cooling" && status != "deleting") {
		return false, ErrState
	}
	return true, nil
}

func (s *Service) erasePhase(ctx context.Context, j eraseJob) error {
	if j.phase == "vectors" || j.phase == "objects" {
		return s.eraseStorage(ctx, j)
	}
	if s.retirePayments != nil && (j.phase == "cooling" || j.phase == "sql") {
		current, err := s.currentErasure(ctx, s.db, j, "")
		if err != nil || !current {
			return err
		}
		// Provider reconciliation may do I/O. The transaction below rechecks
		// this lease and all local financial gates before deleting anything.
		if err := s.retirePayments(ctx, j.tid); err != nil {
			return errors.Join(errFinance, err)
		}
	}
	cat, err := s.catalog(ctx)
	if err != nil {
		return err
	}
	var rels []relation
	var order []string
	if j.phase == "sql" {
		// An older worker may have moved this job past cooling without
		// discarding the credentials. Clear them before external cache I/O.
		if current, err := s.retireBotsBeforeSQL(ctx, cat, j); err != nil || !current {
			return err
		}
		if s.eraseTelegramCache != nil {
			// Private Bot ownership is still present here. Purge its buckets
			// before SQL erasure makes the account available for rebinding.
			if err := s.clearCachedRouting(ctx, cat, j); err != nil {
				return err
			}
		}
		rels, err = s.relations(ctx, cat)
		if err != nil {
			return err
		}
		order, err = deletionOrder(cat, rels)
		if err != nil {
			return err
		}
	}
	tx, err := s.beginWork(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := s.currentErasure(ctx, tx, j, s.lock())
	if err != nil || !current {
		return err
	}
	next := ""
	switch j.phase {
	case "cooling":
		// A running export holds a generation lease; let its bounded upload finish before sweeping objects.
		var active int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tenant_exports WHERE tenant_id=? AND state='building' AND due_at>?`, j.tid, s.now().Unix()).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			return ErrState
		}
		if err = s.checkBackends(ctx, tx, cat, j); err != nil {
			return err
		}
		if err = s.recordFinances(ctx, tx, cat, j); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE tenants SET status='deleting' WHERE id=? AND status='cooling'", j.tid); err != nil {
			return err
		}
		if err = s.clearRouting(ctx, tx, cat, j.tid); err != nil {
			return err
		}
		if cat["auth_sessions"]["revoked_at"] {
			if _, err = tx.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at=COALESCE(revoked_at,?) WHERE tenant_id=?`, s.now().UTC().Format("2006-01-02 15:04:05.000000"), j.tid); err != nil {
				return err
			}
		}
		if cat["tenant_api_keys"]["tenant_id"] {
			if _, err = tx.ExecContext(ctx, `DELETE FROM tenant_api_keys WHERE tenant_id=?`, j.tid); err != nil {
				return err
			}
		}
		if err = retireTenantBots(ctx, tx, cat, j.tid); err != nil {
			return err
		}
		if cat["shared_knowledge_grants"]["tenant_id"] {
			if _, err = tx.ExecContext(ctx, `UPDATE shared_knowledge_grants SET active_marker=NULL,state='revoked' WHERE tenant_id=?`, j.tid); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE tenant_exports SET ticket_hash='',ticket_until=0,state='erasing' WHERE tenant_id=?`, j.tid); err != nil {
			return err
		}
		next = "sql"
	case "sql":
		// Jobs can resume here after running cooling on a previous binary.
		if err = s.clearRouting(ctx, tx, cat, j.tid); err != nil {
			return err
		}
		if err = checkBoundaries(ctx, tx, rels, j.tid); err != nil {
			return err
		}
		if err = s.recordFinances(ctx, tx, cat, j); err != nil {
			return err
		}
		next = "vectors"
		for _, table := range order {
			q := "DELETE FROM " + ident(table) + " WHERE tenant_id=?"
			if s.dialect == database.DialectMySQL {
				if table == "managed_chat_takeover_requests" && cat["managed_chat_takeover_notices"]["created_at_ms"] {
					if err := preserveTakeoverNotices(ctx, tx, j.tid); err != nil {
						return err
					}
					q += " ORDER BY " + takeoverEraseOrder
				}
				q += fmt.Sprintf(" LIMIT %d", eraseSQLBatchSize)
			}
			res, err := tx.ExecContext(ctx, q, j.tid)
			if err != nil {
				return err
			}
			count, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if s.dialect == database.DialectMySQL && count >= eraseSQLBatchSize {
				next = "sql"
				break
			}
		}
	case "finish":
		var outstanding int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tenant_storage_locations WHERE tenant_id=? AND swept=FALSE`, j.tid).Scan(&outstanding); err != nil {
			return err
		}
		if outstanding > 0 {
			next = "vectors"
			break
		}
		// Recheck every discoverable tenant-owned table before removing the tenant.
		// If a settlement or worker raced cleanup, sweep again and reverify external stores.
		for table, cols := range cat {
			if !cols["tenant_id"] || table == "tenant_erasure_jobs" || table == "tenant_exports" || table == "tenant_storage_locations" {
				continue
			}
			if !identifier.MatchString(table) {
				return errOwnership
			}
			var one int
			err := tx.QueryRowContext(ctx, "SELECT 1 FROM "+ident(table)+" WHERE tenant_id=? LIMIT 1", j.tid).Scan(&one)
			if err == nil {
				next = "sql"
				if _, err = tx.ExecContext(ctx, `UPDATE tenant_storage_locations SET swept=FALSE WHERE tenant_id=?`, j.tid); err != nil {
					return err
				}
				break
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if next == "" {
			purgeAfter := int64(0)
			if s.FinancialRetentionDays > 0 {
				purgeAfter = s.now().AddDate(0, 0, s.FinancialRetentionDays).Unix()
				if cat["retired_payment_refs"]["receipt"] {
					// The callback locks references before writing evidence.
					// Keep the same lock order at finalization.
					if _, err = tx.ExecContext(ctx, `UPDATE retired_payment_refs SET purge_after=? WHERE receipt=?`, purgeAfter, j.receipt); err != nil {
						return err
					}
				}
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO erased_financial_records(receipt,category,record_ref,event_time,event_type,amount_micros,balance_micros,currency,provider) VALUES(?,'lifecycle',?,?,'erasure_completed',0,0,'','')`, j.receipt, tokenDigest(j.receipt+"/finished"), s.now().UTC().Format(time.RFC3339)); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM tenant_exports WHERE tenant_id=?`, j.tid); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM tenant_storage_locations WHERE tenant_id=?`, j.tid); err != nil {
				return err
			}
			if purgeAfter > 0 {
				if _, err = tx.ExecContext(ctx, `UPDATE erased_financial_records SET purge_after=? WHERE receipt=?`, purgeAfter, j.receipt); err != nil {
					return err
				}
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM tenants WHERE id=? AND status='deleting'", j.tid); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM tenant_erasure_jobs WHERE tenant_id=? AND lease_id=?`, j.tid, j.lease); err != nil {
				return err
			}
			return tx.Commit()
		}
	default:
		return ErrState
	}
	return s.advanceErasure(ctx, tx, j, next)
}

// V71 writers can still create notices without a display projection after V72
// is applied. Preserve the foreign tenant's notice before deleting the exact
// same ordered batch of requests under the requesting tenant's erasure lock.
func preserveTakeoverNotices(ctx context.Context, tx *sql.Tx, tid string) error {
	//nolint:tenantsql // Copy verified chat display fields only to the notice already linked to the erased tenant's request.
	_, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE managed_chat_takeover_notices n
		JOIN (SELECT id,telegram_chat_id,title,created_at_ms FROM managed_chat_takeover_requests
			WHERE tenant_id=? ORDER BY %s LIMIT %d) r ON r.id=n.request_id
		SET n.telegram_chat_id=COALESCE(n.telegram_chat_id,r.telegram_chat_id),
		    n.title=COALESCE(n.title,r.title),n.created_at_ms=COALESCE(n.created_at_ms,r.created_at_ms)
		WHERE n.tenant_id<>? AND (n.telegram_chat_id IS NULL OR n.title IS NULL OR n.created_at_ms IS NULL)`,
		takeoverEraseOrder, eraseSQLBatchSize), tid, tid)
	return err
}

func (s *Service) advanceErasure(ctx context.Context, tx *sql.Tx, j eraseJob, next string) error {
	_, err := tx.ExecContext(ctx, `UPDATE tenant_erasure_jobs SET phase=?,lease_id='',reason_code='',due_at=? WHERE tenant_id=? AND receipt=? AND lease_id=?`, next, s.now().Unix(), j.tid, j.receipt, j.lease)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) trackQuery() string {
	q := `INSERT INTO tenant_storage_locations(tenant_id,kind,backend,swept) VALUES(?,?,?,FALSE)`
	if s.dialect == database.DialectMySQL {
		return q + " ON DUPLICATE KEY UPDATE swept=FALSE"
	}
	return q + " ON CONFLICT(tenant_id,kind,backend) DO UPDATE SET swept=FALSE"
}
func (s *Service) TrackVector(ctx context.Context) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if s.vectorID == "" {
		return ErrUnavailable
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	if err = tx.QueryRowContext(ctx, "SELECT status FROM tenants WHERE id=?"+s.lock(), tid).Scan(&status); err != nil {
		return err
	}
	if status != "active" {
		return ErrState
	}
	if _, err = tx.ExecContext(ctx, s.trackQuery(), tid, "vectors", s.vectorID); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Service) checkBackends(ctx context.Context, tx *sql.Tx, c catalogue, j eraseJob) error {
	targets := map[string]map[string]bool{"objects": {}, "vectors": {}}
	for _, id := range []string{j.objects, s.objectID} {
		if id != "" {
			targets["objects"][id] = true
		}
	}
	for _, id := range []string{j.vectors, s.vectorID} {
		if id != "" {
			targets["vectors"][id] = true
		}
	}
	for _, table := range []string{"media_objects", "tenant_exports"} {
		if !c[table]["backend"] {
			continue
		}
		rows, err := tx.QueryContext(ctx, "SELECT DISTINCT backend FROM "+ident(table)+" WHERE tenant_id=?", j.tid)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			if id != "" {
				targets["objects"][id] = true
			}
		}
		rows.Close()
		if err != nil {
			return err
		}
		if err = rows.Err(); err != nil {
			return err
		}
	}
	if len(targets["vectors"]) == 0 {
		var known int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tenant_storage_locations WHERE tenant_id=? AND kind='vectors'`, j.tid).Scan(&known); err != nil {
			return err
		}
		if known == 0 {
			for _, table := range []string{"private_archive_indexes", "shared_knowledge_indexes"} {
				if !c[table]["tenant_id"] {
					continue
				}
				var n int
				if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+ident(table)+" WHERE tenant_id=?", j.tid).Scan(&n); err != nil {
					return err
				}
				if n > 0 {
					return ErrUnavailable
				}
			}
		}
	}
	for kind, ids := range targets {
		for id := range ids {
			if _, err := tx.ExecContext(ctx, s.trackQuery(), j.tid, kind, id); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *Service) eraseStorage(ctx context.Context, j eraseJob) error {
	current, err := s.currentErasure(ctx, s.db, j, "")
	if err != nil || !current {
		return err
	}
	// Deleting is irreversible. The I/O is idempotent and the claim outlives the
	// work context, so a slow backend can run without occupying a SQL connection.
	backend, err := s.purgeBackend(ctx, j)
	if err != nil {
		return err
	}
	tx, err := s.beginWork(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err = s.currentErasure(ctx, tx, j, s.lock())
	if err != nil || !current {
		return err
	}
	if backend != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE tenant_storage_locations SET swept=TRUE WHERE tenant_id=? AND kind=? AND backend=?`,
			j.tid, j.phase, backend); err != nil {
			return err
		}
	}
	var pending bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tenant_storage_locations
		WHERE tenant_id=? AND kind=? AND swept=FALSE)`, j.tid, j.phase).Scan(&pending); err != nil {
		return err
	}
	next := j.phase
	if !pending {
		next = "finish"
		if j.phase == "vectors" {
			next = "objects"
		}
	}
	return s.advanceErasure(ctx, tx, j, next)
}

func (s *Service) purgeBackend(ctx context.Context, j eraseJob) (string, error) {
	configured := s.objectID
	if j.phase == "vectors" {
		configured = s.vectorID
	}
	var backend string
	err := s.db.QueryRowContext(ctx, `SELECT backend FROM tenant_storage_locations
		WHERE tenant_id=? AND kind=? AND swept=FALSE ORDER BY (backend=?) DESC,backend LIMIT 1`,
		j.tid, j.phase, configured).Scan(&backend)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if configured == "" || backend != configured {
		return "", ErrUnavailable
	}
	if j.phase == "vectors" {
		if s.vectors == nil {
			return "", ErrUnavailable
		}
		if err = s.vectors.PurgeTenant(ctx); err != nil {
			return "", errors.Join(ErrUnavailable, err)
		}
		return backend, nil
	}
	eraser, ok := s.objects.(storage.TenantEraser)
	if !ok {
		return "", ErrUnavailable
	}
	done, err := eraser.PurgeTenant(ctx)
	if err != nil {
		return "", errors.Join(ErrUnavailable, err)
	}
	if !done {
		return "", nil
	}
	return backend, nil
}

func (s *Service) clearCachedRouting(ctx context.Context, c catalogue, j eraseJob) error {
	current, err := s.currentErasure(ctx, s.db, j, "")
	if err != nil || !current {
		return err
	}
	var ids []int64
	if c["tenant_custom_bots"]["tenant_id"] && c["tenant_custom_bots"]["bot_id"] {
		rows, err := s.db.QueryContext(ctx, `SELECT bot_id FROM tenant_custom_bots WHERE tenant_id=?`, j.tid)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err = rows.Scan(&id); err != nil {
				break
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err != nil {
			return err
		}
		if err = rows.Err(); err != nil {
			return err
		}
	}
	if err := s.eraseTelegramCache(ctx, j.tid, ids); err != nil {
		return errors.Join(ErrUnavailable, err)
	}
	return nil
}

func (s *Service) retireBotsBeforeSQL(ctx context.Context, c catalogue, j eraseJob) (bool, error) {
	tx, err := s.beginWork(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	current, err := s.currentErasure(ctx, tx, j, s.lock())
	if err != nil || !current {
		return current, err
	}
	if err := retireTenantBots(ctx, tx, c, j.tid); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func retireTenantBots(ctx context.Context, tx *sql.Tx, c catalogue, tid string) error {
	if columns := c["tenant_userbots"]; columns["tenant_id"] {
		var onlineFields, onlinePending string
		if columns["online_fence"] {
			onlineFields += ",online_fence=''"
			onlinePending += " OR online_fence<>''"
		}
		if columns["online_until"] {
			onlineFields += ",online_until=0"
			onlinePending += " OR online_until<>0"
		}
		query := fmt.Sprintf(`UPDATE tenant_userbots SET state='disabled',generation=generation+1,
			session_box=NULL,prompt_box=NULL,proof_box=NULL,prompt_nonce='',prompt_kind='',prompt_until=0,
			fence='',lease_until=0,deadline_ms=0,next_ms=0,last_error=''%s
			WHERE tenant_id=? AND (state<>'disabled' OR session_box IS NOT NULL OR prompt_box IS NOT NULL
			OR proof_box IS NOT NULL OR prompt_nonce<>'' OR prompt_kind<>'' OR prompt_until<>0
			OR fence<>'' OR lease_until<>0 OR deadline_ms<>0 OR next_ms<>0%s)`, onlineFields, onlinePending)
		if _, err := tx.ExecContext(ctx, query, tid); err != nil {
			return err
		}
	}
	if c["userbot_peer_cache"]["tenant_id"] {
		if _, err := tx.ExecContext(ctx, `DELETE FROM userbot_peer_cache WHERE tenant_id=?`, tid); err != nil {
			return err
		}
	}
	if c["userbot_history_jobs"]["invite_box"] {
		if _, err := tx.ExecContext(ctx, `UPDATE userbot_history_jobs
			SET state=CASE WHEN state='queued' THEN 'cancelled' ELSE state END,invite_box=NULL
			WHERE tenant_id=? AND (state='queued' OR invite_box IS NOT NULL)`, tid); err != nil {
			return err
		}
	}
	if c["tenant_custom_bots"]["credential"] {
		// Keep the Bot ID reserved for this tenant until Redis routing cleanup.
		if _, err := tx.ExecContext(ctx, `UPDATE tenant_custom_bots SET status='disabled',
			generation=generation+1,credential=NULL,registered_url='',next_retry=0,last_error=''
			WHERE tenant_id=? AND (status<>'disabled' OR credential IS NOT NULL OR registered_url<>'')`, tid); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) clearRouting(ctx context.Context, tx *sql.Tx, c catalogue, tid string) error {
	if c["telegram_webhook_send_limits"]["bucket_key"] {
		_, err := tx.ExecContext(ctx, "DELETE FROM telegram_webhook_send_limits WHERE bucket_key=?", "tenant:"+tid)
		if err != nil {
			return err
		}
	}
	if partitions := c["telegram_webhook_partitions"]; partitions["account_id"] && partitions["partition_key"] {
		if _, err := tx.ExecContext(ctx, `DELETE FROM telegram_webhook_partitions
			WHERE account_id='assistant' AND partition_key=?`, "ai:"+tid); err != nil {
			return err
		}
		if c["managed_chats"]["id"] && c["managed_chats"]["tenant_id"] {
			prefix := "'asset:' || id"
			if s.dialect == database.DialectMySQL {
				prefix = "CONCAT('asset:',id)"
			}
			query := `DELETE FROM telegram_webhook_partitions WHERE account_id IN ('main','main-native')
				AND partition_key IN (SELECT ` + prefix + ` FROM managed_chats WHERE tenant_id=?)`
			if _, err := tx.ExecContext(ctx, query, tid); err != nil {
				return err
			}
		}
	}
	if c["tenant_custom_bots"]["tenant_id"] {
		rows, err := tx.QueryContext(ctx, `SELECT id,bot_id FROM tenant_custom_bots WHERE tenant_id=?`, tid)
		if err != nil {
			return err
		}
		type account struct {
			id  string
			bot int64
		}
		var accounts []account
		for rows.Next() {
			var a account
			if err = rows.Scan(&a.id, &a.bot); err != nil {
				break
			}
			accounts = append(accounts, a)
		}
		rows.Close()
		if err != nil {
			return err
		}
		if err = rows.Err(); err != nil {
			return err
		}
		for _, a := range accounts {
			for _, table := range []string{"telegram_webhook_partitions", "telegram_webhook_send_limits"} {
				if !c[table]["account_id"] {
					continue
				}
				if _, err = tx.ExecContext(ctx, "DELETE FROM "+ident(table)+" WHERE account_id=? AND bot_id=?", "custom-"+a.id, a.bot); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func (s *Service) recordFinances(ctx context.Context, tx *sql.Tx, c catalogue, j eraseJob) error {
	for _, pending := range []struct{ table, column, condition string }{
		{"billing_auto_charges", "tenant_id", "state IN ('new','creating','prepared','confirming','pending','review')"},
		{"billing_stripe_adjustments", "tenant_id", "state IN ('pending','review')"},
		{"billing_stripe_links", "tenant_id", "term_state='review'"},
		{"billing_paddle_adjustments", "tenant_id", "(state IN ('pending','review') OR term_state='review')"},
		{"billing_stars_checkouts", "tenant_id", "(term_state='review' OR (refunded_charge_id IS NOT NULL AND charge_id IS NULL))"},
		{"billing_stars_history_reviews", "tenant_id", "1=1"},
		{"payment_orders", "retirement_closed_at", "status IN ('pending','failed') AND retirement_closed_at=0"},
		{"billing_stripe_checkouts", "retirement_closed_at", "order_id='' AND retirement_closed_at=0"},
		{"billing_paddle_checkouts", "retirement_closed_at", "order_id='' AND retirement_closed_at=0"},
	} {
		if c[pending.table]["tenant_id"] && c[pending.table][pending.column] {
			var n int
			err := tx.QueryRowContext(ctx, "SELECT 1 FROM "+ident(pending.table)+" WHERE tenant_id=? AND "+pending.condition+" LIMIT 1", j.tid).Scan(&n)
			if err == nil {
				return errFinance
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
	}
	if c["billing_inference_calls"]["state"] {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM billing_inference_calls WHERE tenant_id=? AND state NOT IN ('settled','voided')`, j.tid).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			return errFinance
		}
	}
	if s.retired != nil && c["retired_payment_refs"]["receipt"] {
		if err := s.archivePaymentRefs(ctx, tx, j); err != nil {
			return err
		}
	}
	type line struct {
		ref, at, kind, provider, currency string
		amount, balance                   int64
	}
	write := func(category string, l line) error {
		q := `INSERT INTO erased_financial_records(receipt,category,record_ref,event_time,event_type,amount_micros,balance_micros,currency,provider) VALUES(?,?,?,?,?,?,?,?,?)`
		if s.dialect == database.DialectMySQL {
			q += " ON DUPLICATE KEY UPDATE event_type=VALUES(event_type),amount_micros=VALUES(amount_micros),balance_micros=VALUES(balance_micros)"
		} else {
			q += " ON CONFLICT(receipt,category,record_ref) DO UPDATE SET event_type=excluded.event_type,amount_micros=excluded.amount_micros,balance_micros=excluded.balance_micros"
		}
		_, err := tx.ExecContext(ctx, q, j.receipt, category, tokenDigest(j.receipt+"\x00"+category+"\x00"+l.ref), l.at, l.kind, l.amount, l.balance, l.currency, l.provider)
		return err
	}
	if c["billing_accounts"]["available_balance_micros"] {
		var reserved int64
		l := line{ref: "closing", kind: "closing_balance", currency: "USD", at: s.now().UTC().Format(time.RFC3339)}
		err := tx.QueryRowContext(ctx, `SELECT available_balance_micros,reserved_exposure_micros FROM billing_accounts WHERE tenant_id=?`+s.lock(), j.tid).Scan(&l.balance, &reserved)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if reserved != 0 {
			return errFinance
		}
		if err == nil {
			if err = write("wallet", l); err != nil {
				return err
			}
		}
	}
	// Preserve amounts and dated reconciliation references, never prompts, idempotency keys, free-text notes, identities or original tenant IDs.
	for _, spec := range []struct{ table, category, key, query string }{
		{"payment_orders", "payment", "id", `SELECT external_order_id,CAST(created_at AS CHAR),status,provider,currency,amount_micros,credits_micros FROM payment_orders WHERE tenant_id=?`},
		{"usage_ledger", "ledger", "public_id", `SELECT public_id,CAST(created_at AS CHAR),entry_type,'','USD',amount_micros,balance_after_micros FROM usage_ledger WHERE tenant_id=?`},
		{"billing_payment_movements", "payment_adjustment", "m.id", `SELECT m.id,CAST(m.created_at AS CHAR),m.kind,o.provider,o.currency,m.amount_micros,m.wallet_change
			FROM billing_payment_movements m JOIN payment_orders o ON o.tenant_id=m.tenant_id AND o.id=m.order_id WHERE m.tenant_id=?`},
	} {
		if !c[spec.table]["tenant_id"] {
			continue
		}
		// Keyset by primary public reference so retention is bounded in process memory.
		key := spec.key
		last := ""
		for {
			base := "SELECT " + key + "," + spec.query[len("SELECT "):] + " AND " + key + ">? ORDER BY " + key + " LIMIT 256"
			rows, err := tx.QueryContext(ctx, base, j.tid, last)
			if err != nil {
				return err
			}
			batch := make([]line, 0, 256)
			for rows.Next() {
				var l line
				if err = rows.Scan(&last, &l.ref, &l.at, &l.kind, &l.provider, &l.currency, &l.amount, &l.balance); err != nil {
					break
				}
				if l.ref == "" {
					l.ref = last
				}
				l.ref = l.provider + ":" + l.ref
				batch = append(batch, l)
			}
			rows.Close()
			if err != nil {
				return err
			}
			if err = rows.Err(); err != nil {
				return err
			}
			for _, l := range batch {
				if err = write(spec.category, l); err != nil {
					return err
				}
			}
			if len(batch) < 256 {
				break
			}
		}
	}
	return write("lifecycle", line{ref: "erasure", at: s.now().UTC().Format(time.RFC3339), kind: "erasure_started", currency: ""})
}
