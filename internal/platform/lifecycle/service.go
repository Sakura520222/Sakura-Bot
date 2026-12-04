// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package lifecycle

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/retiredpayments"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const Cooling = 7 * 24 * time.Hour
const exportTTL = 24 * time.Hour
const jobTimeout = 5 * time.Minute
const jobLease = 6 * time.Minute

var ErrDenied = errors.New("tenant owner session required")
var ErrState = errors.New("tenant lifecycle state changed")
var ErrUnavailable = errors.New("required lifecycle storage unavailable")
var ErrMissing = errors.New("lifecycle object not found")
var errFinance = errors.New("unsettled financial entries")
var errOwnership = errors.New("cross-tenant data relationship requires repair")

type Service struct {
	FinancialRetentionDays int
	db                     *sql.DB
	dialect                database.Dialect
	objects                storage.ObjectStorage
	objectID               string
	vectors                vectorstore.TenantEraser
	vectorID               string
	eraseTelegramCache     func(context.Context, string, []int64) error
	retirePayments         func(context.Context, string) error
	retired                *retiredpayments.Store
	now                    func() time.Time
}

func New(db *database.PlatformDB, dialect database.Dialect, obj storage.ObjectStorage, objectID string, vectors vectorstore.TenantEraser, vectorID string) *Service {
	return &Service{db: db.Raw(), dialect: dialect, objects: obj, objectID: objectID, vectors: vectors, vectorID: vectorID, now: time.Now}
}

func (s *Service) UseRetiredPaymentKeys(keys *crypto.KeyRing) {
	if s.dialect == database.DialectMySQL {
		s.retired = retiredpayments.New(s.db, keys)
	}
}

func (s *Service) UseTelegramCacheEraser(erase func(context.Context, string, []int64) error) {
	s.eraseTelegramCache = erase
}

// UsePaymentRetirement installs the idempotent payment reconciliation step. It
// runs outside a SQL transaction after the erasure lease is verified.
func (s *Service) UsePaymentRetirement(retire func(context.Context, string) error) {
	s.retirePayments = retire
}

func (s *Service) lock() string {
	if s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}

func (s *Service) beginWork(ctx context.Context) (*sql.Tx, error) {
	if s.dialect == database.DialectMySQL {
		return s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	}
	return s.db.BeginTx(ctx, nil)
}

type State struct {
	Status   string   `json:"status"`
	Owner    bool     `json:"owner"`
	Reserved bool     `json:"reserved"`
	Receipt  string   `json:"receipt,omitempty"`
	Deadline int64    `json:"deadline,omitempty"`
	Phase    string   `json:"phase,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Exports  []Export `json:"exports,omitempty"`
}
type Export struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Created int64  `json:"created_at"`
	Expires int64  `json:"expires_at"`
	Size    int64  `json:"size"`
	Reason  string `json:"reason,omitempty"`
}
type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Service) membership(ctx context.Context, q queryer, lock bool) (tenant.Context, string, bool, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return tc, "", false, err
	}
	var status, role string
	sqlText := `SELECT t.status,m.role FROM tenants t JOIN tenant_members m ON m.tenant_id=t.id AND m.user_id=? AND m.status='active' WHERE t.id=?`
	if lock {
		sqlText += s.lock()
	}
	err = q.QueryRowContext(ctx, sqlText, tc.ActorID, tc.TenantID).Scan(&status, &role)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrDenied
	}
	return tc, status, role == tenant.RoleTenantOwner, err
}
func (s *Service) withOwner(ctx context.Context, fn func(*sql.Tx, tenant.Context, string) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tc, status, owner, err := s.membership(ctx, tx, true)
	if err != nil {
		return err
	}
	if !owner {
		return ErrDenied
	}
	if err = fn(tx, tc, status); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Service) State(ctx context.Context) (State, error) {
	tc, status, owner, err := s.membership(ctx, s.db, false)
	st := State{Status: status, Owner: owner, Reserved: tc.TenantID == tenant.DefaultTenantID}
	if err != nil {
		return st, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT receipt,deadline,phase,reason_code FROM tenant_erasure_jobs WHERE tenant_id=?`, tc.TenantID).Scan(&st.Receipt, &st.Deadline, &st.Phase, &st.Reason)
	if !owner {
		st.Receipt = ""
		st.Reason = ""
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	if !owner {
		return st, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,state,created_at,expires_at,byte_count,reason_code FROM tenant_exports WHERE tenant_id=? AND expires_at>? ORDER BY created_at DESC LIMIT 10`, tc.TenantID, s.now().Unix())
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var e Export
		if err := rows.Scan(&e.ID, &e.State, &e.Created, &e.Expires, &e.Size, &e.Reason); err != nil {
			return st, err
		}
		st.Exports = append(st.Exports, e)
	}
	return st, rows.Err()
}
func (s *Service) Frozen(ctx context.Context, tid string) (bool, error) {
	var status string
	err := s.db.QueryRowContext(ctx, "SELECT status FROM tenants WHERE id=?", tid).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return status == "cooling" || status == "deleting", err
}

type MemberNotice struct {
	TenantID   string `json:"tenant_id"`
	TenantName string `json:"tenant_name"`
	Status     string `json:"status"`
	Deadline   int64  `json:"deadline"`
}

// MemberNotices follows the authenticated actor's memberships across tenants.
// Receipt and internal erasure progress remain in the owner and operator views.
func (s *Service) MemberNotices(ctx context.Context) ([]MemberNotice, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil || tc.ActorID == "" {
		return nil, ErrDenied
	}
	rows, err := s.db.QueryContext(ctx, `SELECT t.id,t.name,t.status,e.deadline
		FROM tenant_members m
		JOIN platform_users u ON u.id=m.user_id AND u.status='active'
		JOIN tenants t ON t.id=m.tenant_id AND t.status IN ('cooling','deleting')
		JOIN tenant_erasure_jobs e ON e.tenant_id=m.tenant_id
		WHERE m.user_id=? AND m.status='active'
		ORDER BY e.deadline,t.id`, tc.ActorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []MemberNotice{}
	for rows.Next() {
		var item MemberNotice
		if err := rows.Scan(&item.TenantID, &item.TenantName, &item.Status, &item.Deadline); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Service) Schedule(ctx context.Context, confirm string) error {
	return s.withOwner(ctx, func(tx *sql.Tx, tc tenant.Context, status string) error {
		if confirm != tc.TenantID || tc.TenantID == tenant.DefaultTenantID {
			return ErrDenied
		}
		if status == "cooling" {
			return nil
		}
		if status != "active" {
			return ErrState
		}
		now := s.now().Unix()
		deadline := s.now().Add(Cooling).Unix()
		_, err := tx.ExecContext(ctx, `INSERT INTO tenant_erasure_jobs(tenant_id,receipt,phase,requested_at,deadline,due_at,object_backend,vector_backend) VALUES(?,?,'cooling',?,?,?,?,?)`, tc.TenantID, database.NewUUIDv7Hex(), now, deadline, deadline, s.objectID, s.vectorID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE tenants SET status='cooling' WHERE id=? AND status='active'", tc.TenantID)
		return err
	})
}
func (s *Service) Cancel(ctx context.Context) error {
	return s.withOwner(ctx, func(tx *sql.Tx, tc tenant.Context, status string) error {
		if status != "cooling" {
			return ErrState
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM tenant_erasure_jobs WHERE tenant_id=? AND phase='cooling' AND deadline>?`, tc.TenantID, s.now().Unix())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrState
		}
		_, err = tx.ExecContext(ctx, "UPDATE tenants SET status='active' WHERE id=? AND status='cooling'", tc.TenantID)
		return err
	})
}
func (s *Service) RequestExport(ctx context.Context) (string, error) {
	var id string
	err := s.withOwner(ctx, func(tx *sql.Tx, tc tenant.Context, status string) error {
		if status != "active" && status != "cooling" {
			return ErrState
		}
		if s.objects == nil {
			return ErrUnavailable
		}
		err := tx.QueryRowContext(ctx, `SELECT id FROM tenant_exports WHERE tenant_id=? AND state IN ('queued','building','ready') AND expires_at>? ORDER BY created_at DESC LIMIT 1`, tc.TenantID, s.now().Unix()).Scan(&id)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		id = database.NewUUIDv7Hex()
		now := s.now().Unix()
		_, err = tx.ExecContext(ctx, `INSERT INTO tenant_exports(id,tenant_id,requested_by,state,created_at,expires_at,due_at,backend) VALUES(?,?,?,'queued',?,?,?,?)`, id, tc.TenantID, tc.ActorID, now, s.now().Add(exportTTL).Unix(), now, s.objectID)
		return err
	})
	return id, err
}
func tokenDigest(v string) string { sum := sha256.Sum256([]byte(v)); return hex.EncodeToString(sum[:]) }
func (s *Service) Ticket(ctx context.Context, id string) (string, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(key[:])
	err := s.withOwner(ctx, func(tx *sql.Tx, tc tenant.Context, status string) error {
		if status != "active" && status != "cooling" {
			return ErrState
		}
		res, err := tx.ExecContext(ctx, `UPDATE tenant_exports SET ticket_hash=?,ticket_until=? WHERE tenant_id=? AND id=? AND state='ready' AND expires_at>?`, tokenDigest(token), s.now().Add(10*time.Minute).Unix(), tc.TenantID, id, s.now().Unix())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n != 1 {
			return ErrMissing
		}
		return err
	})
	return token, err
}
func (s *Service) Run(ctx context.Context, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	var workers sync.WaitGroup
	if s.dialect == database.DialectMySQL {
		for range 2 {
			workers.Go(func() { s.workLoop(ctx, logger, s.stepErase) })
		}
		workers.Go(func() { s.workLoop(ctx, logger, s.stepExport) })
	} else {
		workers.Go(func() { s.workLoop(ctx, logger, s.Step) })
	}
	s.pruneFinances(ctx, logger)
	workers.Wait()
	return nil
}

func (s *Service) workLoop(ctx context.Context, logger *slog.Logger, step func(context.Context) (bool, error)) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		worked, err := step(ctx)
		if err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "租户生命周期任务延后重试", "error_type", errorCode(err))
		}
		wait := 3 * time.Second
		if worked && err == nil {
			wait = 100 * time.Millisecond
		}
		timer.Reset(wait)
	}
}

func (s *Service) pruneFinances(ctx context.Context, logger *slog.Logger) {
	q := "DELETE FROM erased_financial_records WHERE purge_after>0 AND purge_after<=?"
	if s.dialect == database.DialectMySQL {
		q += " LIMIT 5000"
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if _, err := s.db.ExecContext(ctx, q, s.now().Unix()); err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "脱敏财务记录到期清理稍后重试")
		}
		if s.dialect == database.DialectMySQL {
			if _, err := s.db.ExecContext(ctx, `DELETE FROM retired_payment_refs WHERE purge_after>0 AND purge_after<=? LIMIT 5000`, s.now().Unix()); err != nil && ctx.Err() == nil {
				logger.WarnContext(ctx, "退役付款引用到期清理稍后重试")
			}
		}
		timer.Reset(time.Hour)
	}
}
func errorCode(err error) string {
	switch {
	case errors.Is(err, errFinance):
		return "finance_review"
	case errors.Is(err, ErrUnavailable):
		return "storage_unavailable"
	case errors.Is(err, errOwnership):
		return "ownership_review"
	default:
		return "retry_pending"
	}
}

type QueueEntry struct {
	Tenant   string `json:"tenant_id"`
	Phase    string `json:"phase"`
	Deadline int64  `json:"deadline"`
	Reason   string `json:"reason_code"`
}

func (s *Service) Queue(ctx context.Context) ([]QueueEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tenant_id,phase,deadline,reason_code FROM tenant_erasure_jobs ORDER BY due_at,tenant_id LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []QueueEntry{}
	for rows.Next() {
		var e QueueEntry
		if err := rows.Scan(&e.Tenant, &e.Phase, &e.Deadline, &e.Reason); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
