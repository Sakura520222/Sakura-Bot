// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package audit

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var ErrCursor = errors.New("invalid audit cursor")

// ErrTenantInactive means that an independent audit write reached a tenant
// whose data can no longer receive new audit events.
var ErrTenantInactive = errors.New("cannot audit an inactive or erased tenant")

type Entry struct {
	Action, Actor, Target string
	Success               bool
}

type Event struct {
	ID        string    `json:"id"`
	Action    string    `json:"action"`
	Actor     string    `json:"actor"`
	Target    string    `json:"target,omitempty"`
	Success   bool      `json:"success"`
	CreatedAt time.Time `json:"created_at"`
}

type Page struct {
	Items []Event `json:"items"`
	Next  string  `json:"next,omitempty"`
}

const eventFields = "event_id,action,actor_id,target_id,success,created_at"

type eventExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func AppendTenant(ctx context.Context, db *database.PlatformDB, entry Entry) error {
	if db == nil || db.Raw() == nil {
		return errors.New("audit store unavailable")
	}
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	tx, err := db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Take the same row lock as tenant erasure. A no-op update takes a
	// write lock in MySQL and SQLite, without relying on changed-row counts.
	if _, err := tx.ExecContext(ctx, "UPDATE tenants SET status=status WHERE id=?", tid); err != nil {
		return err
	}
	var status string
	err = tx.QueryRowContext(ctx, "SELECT status FROM tenants WHERE id=?", tid).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTenantInactive
	}
	if err != nil {
		return err
	}
	if status != "active" && status != "cooling" {
		return ErrTenantInactive
	}
	if err := appendEvent(ctx, tx, "tenant", tid, entry); err != nil {
		return err
	}
	return tx.Commit()
}

func AppendTenantTx(ctx context.Context, tx *sql.Tx, entry Entry) error {
	if tx == nil {
		return errors.New("audit transaction unavailable")
	}
	return appendTenant(ctx, tx, entry)
}

func appendTenant(ctx context.Context, exec eventExecutor, entry Entry) error {
	scope, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	return appendEvent(ctx, exec, "tenant", scope.TenantID, entry)
}

func AppendPlatform(ctx context.Context, db *database.PlatformDB, entry Entry) error {
	if db == nil || db.Raw() == nil {
		return errors.New("audit store unavailable")
	}
	return appendEvent(ctx, db.Raw(), "platform", nil, entry)
}

func AppendPlatformTx(ctx context.Context, tx *sql.Tx, entry Entry) error {
	if tx == nil {
		return errors.New("audit transaction unavailable")
	}
	return appendEvent(ctx, tx, "platform", nil, entry)
}

func appendEvent(ctx context.Context, exec eventExecutor, scope string, tenantID any, entry Entry) error {
	if !operationName(entry.Action) {
		return errors.New("invalid audit event")
	}
	if !isID(entry.Actor) && entry.Actor != tenant.LegacyAdminActorID && entry.Actor != "system" {
		entry.Actor = "anonymous"
	}
	var target any
	// Resource IDs are useful evidence. Usernames, links, arbitrary request
	// parameters and provider errors stay out of the operation ledger.
	if isID(entry.Target) {
		target = entry.Target
	}
	_, err := exec.ExecContext(ctx, `INSERT INTO audit_events
		(event_id,tenant_id,scope,actor_id,action,target_id,success) VALUES (?,?,?,?,?,?,?)`,
		database.NewUUIDv7Hex(), tenantID, scope, entry.Actor, entry.Action, target, entry.Success)
	return err
}

func ListTenant(ctx context.Context, db *database.PlatformDB, before string) (Page, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return Page{}, err
	}
	return list(ctx, db, before, "SELECT "+eventFields+" FROM audit_events WHERE tenant_id=? AND scope='tenant'", tid)
}

func ListPlatform(ctx context.Context, db *database.PlatformDB, before string) (Page, error) {
	return list(ctx, db, before, "SELECT "+eventFields+" FROM audit_events WHERE tenant_id IS NULL AND scope='platform'")
}

func list(ctx context.Context, db *database.PlatformDB, before, query string, args ...any) (Page, error) {
	const pageSize = 40
	if before != "" {
		if !isID(before) {
			return Page{}, ErrCursor
		}
		query += " AND event_id<?"
		args = append(args, before)
	}
	if db == nil || db.Raw() == nil {
		return Page{}, errors.New("audit store unavailable")
	}
	rows, err := db.Raw().QueryContext(ctx, query+" ORDER BY event_id DESC LIMIT ?", append(args, pageSize+1)...)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	page := Page{Items: []Event{}}
	for rows.Next() {
		var item Event
		var target sql.NullString
		if err := rows.Scan(&item.ID, &item.Action, &item.Actor, &target, &item.Success, &item.CreatedAt); err != nil {
			return Page{}, err
		}
		if len(page.Items) == pageSize {
			page.Next = page.Items[pageSize-1].ID
			break
		}
		item.Target = target.String
		page.Items = append(page.Items, item)
	}
	return page, rows.Err()
}

func isID(value string) bool {
	return len(value) == 32 && strings.Trim(value, "0123456789abcdef") == ""
}

func operationName(value string) bool {
	return len(value) > 0 && len(value) <= 100 &&
		strings.Trim(value, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ._-") == ""
}
