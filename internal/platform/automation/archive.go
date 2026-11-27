package automation

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

const workflowArchiveAge = 7 * 24 * time.Hour
const workflowArchiveBatchSize = 64

var ErrArchiveEnabled = errors.New("disable workflow archiving before restoring it")
var errArchiveStateChanged = errors.New("workflow archive source changed")

type ArchiveStatus struct {
	Enabled bool
	Runs    int64
}

func (s *Store) ArchiveStatus(ctx context.Context) (ArchiveStatus, error) {
	var state ArchiveStatus
	err := s.db.Raw().QueryRowContext(ctx, `SELECT enabled,(SELECT COUNT(*) FROM workflow_event_archive)
		FROM workflow_archive_control WHERE id=1`).Scan(&state.Enabled, &state.Runs)
	return state, err
}

func (s *Store) SetArchiveEnabled(ctx context.Context, enabled bool) error {
	_, err := s.db.Raw().ExecContext(ctx, `UPDATE workflow_archive_control SET enabled=? WHERE id=1`, enabled)
	return err
}

func (s *Store) archiveWorker(ctx context.Context, logger *slog.Logger) {
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			batch, cancel := context.WithTimeout(ctx, 15*time.Second)
			count, err := s.ArchiveBatch(batch, s.now().Add(-workflowArchiveAge))
			cancel()
			if err != nil && ctx.Err() == nil {
				logger.Warn("工作流终态归档失败", "error", err)
			}
			delay := time.Minute
			if count > 0 {
				logger.Info("已归档工作流终态记录", "runs", count)
				delay = time.Second
			}
			timer.Reset(delay)
		}
	}
}

// ArchiveBatch locks one eligible partition before moving terminal rows. The
// dispatch head and tail remain valid for the remaining live events.
func (s *Store) ArchiveBatch(ctx context.Context, cutoff time.Time) (int, error) {
	tx, err := s.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	claim := ""
	if s.dialect == database.DialectMySQL {
		claim = " FOR UPDATE SKIP LOCKED"
	}
	var enabled bool
	err = tx.QueryRowContext(ctx, `SELECT enabled FROM workflow_archive_control WHERE id=1`+claim).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil || !enabled {
		return 0, err
	}
	var scope head
	err = tx.QueryRowContext(ctx, `SELECT p.tenant_id,p.community_id,p.asset_id,p.head_seq FROM event_partition_locks p
		WHERE EXISTS (SELECT 1 FROM tenants t WHERE t.id=p.tenant_id AND t.status='active')
		AND EXISTS (SELECT 1 FROM event_outbox e JOIN workflow_runs r ON r.id=e.public_id AND r.tenant_id=e.tenant_id
			WHERE e.tenant_id=p.tenant_id AND e.community_id=p.community_id AND e.asset_id=p.asset_id AND e.seq<p.head_seq
			AND r.state IN ('done','cancelled') AND r.updated_at<?)
		ORDER BY p.tenant_id,p.community_id,p.asset_id LIMIT 1`+claim, cutoff.UnixMilli()).
		Scan(&scope.tenant, &scope.community, &scope.asset, &scope.seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.public_id,r.updated_at
		FROM event_outbox e JOIN workflow_runs r ON r.id=e.public_id AND r.tenant_id=e.tenant_id
		WHERE e.tenant_id=? AND e.community_id=? AND e.asset_id=? AND e.seq<?
			AND r.state IN ('done','cancelled') AND r.updated_at<?
		ORDER BY e.seq LIMIT ?`+s.lock(), scope.tenant, scope.community, scope.asset, scope.seq, cutoff.UnixMilli(), workflowArchiveBatchSize)
	if err != nil {
		return 0, err
	}
	type terminalRun struct {
		id string
		at int64
	}
	var runs []terminalRun
	for rows.Next() {
		var run terminalRun
		if err := rows.Scan(&run.id, &run.at); err != nil {
			rows.Close()
			return 0, err
		}
		runs = append(runs, run)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	for _, run := range runs {
		month := time.UnixMilli(run.at).UTC().Format("200601")
		if err := archiveWorkflowRun(ctx, tx, scope.tenant, run.id, month); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(runs), nil
}

func archiveWorkflowRun(ctx context.Context, tx *sql.Tx, tid, id, month string) error {
	if err := archiveOne(tx.ExecContext(ctx, `INSERT INTO workflow_event_archive(
		id,outbox_id,tenant_id,community_id,asset_id,workflow_id,version,seq,kind,source_key,message_id,revision,
		state,branch,step,attempts,approved_by,created_at,updated_at,dead_letter_reason,dead_letter_created_at,archive_month)
		SELECT e.public_id,e.id,e.tenant_id,e.community_id,e.asset_id,e.workflow_id,e.version,e.seq,e.kind,e.source_key,e.message_id,e.revision,
			   r.state,r.branch,r.step,r.attempts,r.approved_by,r.created_at,r.updated_at,d.reason,d.created_at,?
		FROM event_outbox e JOIN workflow_runs r ON r.id=e.public_id AND r.tenant_id=e.tenant_id
		LEFT JOIN event_dead_letters d ON d.run_id=r.id AND d.tenant_id=r.tenant_id
		WHERE e.tenant_id=? AND e.public_id=?`, month, tid, id)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO workflow_action_archive(run_id,step,tenant_id,kind,detail,created_at)
		SELECT run_id,step,tenant_id,kind,detail,created_at FROM workflow_actions WHERE tenant_id=? AND run_id=?`,
		tid, id); err != nil {
		return err
	}
	return archiveOne(tx.ExecContext(ctx, `DELETE FROM event_outbox WHERE tenant_id=? AND public_id=?`, tid, id))
}

func archiveOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errArchiveStateChanged
	}
	return nil
}

// RestoreArchiveBatch returns terminal history to its original tables for a
// downgrade. Archived sequences are already behind the dispatcher head.
func (s *Store) RestoreArchiveBatch(ctx context.Context) (int, error) {
	tx, err := s.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var enabled bool
	err = tx.QueryRowContext(ctx, `SELECT enabled FROM workflow_archive_control WHERE id=1`+s.lock()).Scan(&enabled)
	if err != nil {
		return 0, err
	}
	if enabled {
		return 0, ErrArchiveEnabled
	}
	var scope head
	err = tx.QueryRowContext(ctx, `SELECT p.tenant_id,p.community_id,p.asset_id,p.head_seq FROM event_partition_locks p
		WHERE EXISTS (SELECT 1 FROM workflow_event_archive a
			WHERE a.tenant_id=p.tenant_id AND a.community_id=p.community_id AND a.asset_id=p.asset_id)
		ORDER BY p.tenant_id,p.community_id,p.asset_id LIMIT 1`+s.lock()).
		Scan(&scope.tenant, &scope.community, &scope.asset, &scope.seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,seq FROM workflow_event_archive
		WHERE tenant_id=? AND community_id=? AND asset_id=? ORDER BY seq LIMIT ?`+s.lock(),
		scope.tenant, scope.community, scope.asset, workflowArchiveBatchSize)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		var seq int64
		if err := rows.Scan(&id, &seq); err != nil {
			rows.Close()
			return 0, err
		}
		if seq >= scope.seq {
			rows.Close()
			return 0, errArchiveStateChanged
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := restoreWorkflowRun(ctx, tx, scope.tenant, id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(ids), nil
}

func restoreWorkflowRun(ctx context.Context, tx *sql.Tx, tid, id string) error {
	if err := archiveOne(tx.ExecContext(ctx, `INSERT INTO event_outbox(
		id,public_id,tenant_id,community_id,asset_id,workflow_id,version,seq,kind,source_key,message_id,revision)
		SELECT outbox_id,id,tenant_id,community_id,asset_id,workflow_id,version,seq,kind,source_key,message_id,revision
		FROM workflow_event_archive WHERE tenant_id=? AND id=?`, tid, id)); err != nil {
		return err
	}
	if err := archiveOne(tx.ExecContext(ctx, `INSERT INTO workflow_runs(
		id,tenant_id,community_id,workflow_id,version,state,branch,step,attempts,approved_by,created_at,updated_at)
		SELECT id,tenant_id,community_id,workflow_id,version,state,branch,step,attempts,approved_by,created_at,updated_at
		FROM workflow_event_archive WHERE tenant_id=? AND id=?`, tid, id)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO workflow_actions(run_id,step,tenant_id,kind,detail,created_at)
		SELECT run_id,step,tenant_id,kind,detail,created_at FROM workflow_action_archive WHERE tenant_id=? AND run_id=?`,
		tid, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO event_dead_letters(run_id,tenant_id,reason,created_at)
		SELECT id,tenant_id,dead_letter_reason,dead_letter_created_at FROM workflow_event_archive
		WHERE tenant_id=? AND id=? AND dead_letter_reason IS NOT NULL`, tid, id); err != nil {
		return err
	}
	return archiveOne(tx.ExecContext(ctx, `DELETE FROM workflow_event_archive WHERE tenant_id=? AND id=?`, tid, id))
}
