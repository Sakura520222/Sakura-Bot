// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package automation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/integrations"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type Store struct {
	db      *database.PlatformDB
	dialect database.Dialect
	now     func() time.Time
	admit   func(context.Context, *database.TenantTx) error
}

func New(db *database.PlatformDB, dialect database.Dialect, admit func(context.Context, *database.TenantTx) error) *Store {
	return &Store{db: db, dialect: dialect, now: time.Now, admit: admit}
}
func (s *Store) lock() string {
	if s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}

type Rule struct {
	ID         string     `json:"id"`
	Version    int        `json:"version"`
	Enabled    bool       `json:"enabled"`
	Definition Definition `json:"definition"`
}
type Run struct {
	ID         string `json:"id"`
	WorkflowID string `json:"workflow_id"`
	Version    int    `json:"version"`
	Name       string `json:"name"`
	State      string `json:"state"`
	Step       int    `json:"step"`
	At         int64  `json:"updated_at"`
}
type Activity struct {
	Run    string `json:"run_id"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	At     int64  `json:"created_at"`
}
type AssetTag struct {
	Asset string `json:"asset_id"`
	Label string `json:"label"`
}

type Overview struct {
	Tags     []AssetTag `json:"tags"`
	Rules    []Rule     `json:"items"`
	Runs     []Run      `json:"runs"`
	Activity []Activity `json:"activity"`
}

func (s *Store) ReadForMember(ctx context.Context, cid string) (Overview, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return Overview{}, err
	}
	ok, err := memberAllowed(ctx, s.db.Scoped().QueryRowContext, tc.TenantID, cid, tc.ActorID, false)
	if err != nil {
		return Overview{}, err
	}
	if !ok {
		return Overview{}, ErrDenied
	}
	return s.Overview(ctx, cid)
}

func (s *Store) Overview(ctx context.Context, cid string) (Overview, error) {
	var out Overview
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return out, err
	}
	rows, err := s.db.Scoped().QueryContext(ctx, `SELECT w.id,w.version,w.enabled,v.definition FROM workflows w
		JOIN workflow_versions v ON v.tenant_id=w.tenant_id AND v.workflow_id=w.id AND v.version=w.version
		WHERE w.tenant_id=? AND w.community_id=? AND w.archived=FALSE ORDER BY w.id`, tid, cid)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var rule Rule
		var raw []byte
		if err := rows.Scan(&rule.ID, &rule.Version, &rule.Enabled, &raw); err != nil {
			rows.Close()
			return out, err
		}
		if err := json.Unmarshal(raw, &rule.Definition); err != nil {
			rows.Close()
			return out, err
		}
		out.Rules = append(out.Rules, rule)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, err
	}
	rows, err = s.db.Scoped().QueryContext(ctx, `SELECT id,workflow_id,version,name,state,step,updated_at FROM (
		SELECT * FROM (
			SELECT r.id,r.workflow_id,r.version,w.name,r.state,r.step,r.updated_at,r.created_at
			FROM workflow_runs r JOIN workflows w ON w.tenant_id=r.tenant_id AND w.id=r.workflow_id
			WHERE r.tenant_id=? AND r.community_id=? ORDER BY r.created_at DESC,r.id DESC LIMIT 50
		) live_runs
		UNION ALL
		SELECT * FROM (
			SELECT r.id,r.workflow_id,r.version,w.name,r.state,r.step,r.updated_at,r.created_at
			FROM workflow_event_archive r JOIN workflows w ON w.tenant_id=r.tenant_id AND w.id=r.workflow_id
			WHERE r.tenant_id=? AND r.community_id=? ORDER BY r.created_at DESC,r.id DESC LIMIT 50
		) archived_runs
	) recent_runs ORDER BY created_at DESC,id DESC LIMIT 50`, tid, cid, tid, cid)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var run Run
		if err := rows.Scan(&run.ID, &run.WorkflowID, &run.Version, &run.Name, &run.State, &run.Step, &run.At); err != nil {
			rows.Close()
			return out, err
		}
		out.Runs = append(out.Runs, run)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, err
	}
	rows, err = s.db.Scoped().QueryContext(ctx, `SELECT run_id,kind,detail,created_at FROM (
		SELECT * FROM (
			SELECT a.run_id,a.kind,a.detail,a.created_at,a.step FROM workflow_actions a JOIN workflow_runs r
			ON r.id=a.run_id AND r.tenant_id=a.tenant_id WHERE r.tenant_id=? AND r.community_id=?
			ORDER BY a.created_at DESC,a.run_id DESC,a.step DESC LIMIT 50
		) live_actions
		UNION ALL
		SELECT * FROM (
			SELECT a.run_id,a.kind,a.detail,a.created_at,a.step FROM workflow_action_archive a JOIN workflow_event_archive r
			ON r.id=a.run_id AND r.tenant_id=a.tenant_id WHERE r.tenant_id=? AND r.community_id=?
			ORDER BY a.created_at DESC,a.run_id DESC,a.step DESC LIMIT 50
		) archived_actions
	) recent_actions ORDER BY created_at DESC,run_id DESC,step DESC LIMIT 50`, tid, cid, tid, cid)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var item Activity
		if err := rows.Scan(&item.Run, &item.Kind, &item.Detail, &item.At); err != nil {
			return out, err
		}
		out.Activity = append(out.Activity, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, err
	}
	rows, err = s.db.Scoped().QueryContext(ctx, `SELECT t.asset_id,t.label FROM workflow_asset_tags t JOIN managed_chats m ON m.id=t.asset_id AND m.tenant_id=t.tenant_id WHERE t.tenant_id=? AND m.community_id=? ORDER BY t.asset_id,t.label LIMIT 200`, tid, cid)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var tag AssetTag
		if err := rows.Scan(&tag.Asset, &tag.Label); err != nil {
			return out, err
		}
		out.Tags = append(out.Tags, tag)
	}
	return out, rows.Err()
}

type rowFn func(context.Context, string, ...any) (*sql.Row, error)

func memberAllowed(ctx context.Context, query rowFn, tid, cid, actor string, admin bool) (bool, error) {
	row, err := query(ctx, `SELECT m.role,COALESCE(g.role,'') FROM tenant_members m
		JOIN platform_users u ON u.id=m.user_id AND u.status='active'
		JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
		JOIN communities c ON c.tenant_id=m.tenant_id AND c.id=?
		LEFT JOIN team_community_grants g ON g.tenant_id=m.tenant_id AND g.user_id=m.user_id AND g.community_id=c.id
		WHERE m.tenant_id=? AND m.user_id=? AND m.status='active'`, cid, tid, actor)
	if err != nil {
		return false, err
	}
	var role, grant string
	if err = row.Scan(&role, &grant); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if role == tenant.RoleTenantOwner || role == tenant.RoleTenantAdmin {
		return true, nil
	}
	if role != tenant.RoleCommunityMember {
		return false, nil
	}
	return grant == tenant.RoleCommunityAdmin || (!admin && grant == tenant.RoleOperator), nil
}

func (s *Store) Save(ctx context.Context, cid, id string, expected int, enabled bool, d Definition) (Rule, error) {
	out := Rule{ID: id, Version: expected + 1, Enabled: enabled, Definition: d}
	if err := d.Validate(); err != nil {
		return out, err
	}
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return out, err
	}
	if id == "" {
		if expected != 0 {
			return out, ErrConflict
		}
		out.ID = database.NewUUIDv7Hex()
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return out, err
	}
	err = s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if id == "" && s.admit != nil {
			if err := s.admit(ctx, tx); err != nil {
				return err
			}
		}
		ok, err := memberAllowed(ctx, tx.QueryRowContext, tc.TenantID, cid, tc.ActorID, d.AllowTags)
		if err != nil {
			return err
		}
		if !ok {
			return ErrDenied
		}
		if businessKind(d.Trigger) {
			q := "SELECT id FROM managed_chats WHERE tenant_id=? AND community_id=? AND id=? AND enabled=TRUE"
			if d.Trigger == MemberJoined || d.Trigger == GuardReport {
				q += " AND chat_type IN ('group','supergroup')"
			}
			r, e := tx.QueryRowContext(ctx, q, tc.TenantID, cid, d.Asset)
			if e != nil {
				return e
			}
			var asset string
			e = r.Scan(&asset)
			if errors.Is(e, sql.ErrNoRows) {
				return ErrMissing
			}
			if e != nil {
				return e
			}
		}
		if id == "" {
			_, err = tx.ExecContext(ctx, `INSERT INTO workflows (id,tenant_id,community_id,name,trigger_kind,enabled,version) VALUES (?,?,?,?,?,?,1)`, out.ID, tc.TenantID, cid, strings.TrimSpace(d.Name), d.Trigger, enabled)
		} else {
			var result sql.Result
			result, err = tx.ExecContext(ctx, `UPDATE workflows SET name=?,trigger_kind=?,enabled=?,version=version+1 WHERE tenant_id=? AND community_id=? AND id=? AND version=? AND archived=FALSE`, strings.TrimSpace(d.Name), d.Trigger, enabled, tc.TenantID, cid, id, expected)
			if err == nil {
				if n, e := result.RowsAffected(); e != nil {
					return e
				} else if n != 1 {
					return ErrConflict
				}
			}
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO workflow_versions (tenant_id,workflow_id,version,author_id,definition,created_at) VALUES (?,?,?,?,?,?)`, tc.TenantID, out.ID, out.Version, tc.ActorID, string(raw), s.now().UnixMilli())
		if err != nil {
			return err
		}
		if err := s.configureSchedule(ctx, tx, tc.TenantID, cid, out); err != nil {
			return err
		}
		if !enabled {
			return s.wakeDisabled(ctx, tx, tc.TenantID, cid, out.ID)
		}
		return nil
	})
	return out, err
}

// remove is logical so that past runs retain their immutable versions and audit.
func (s *Store) Remove(ctx context.Context, cid, id string, version int) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	return s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		ok, err := memberAllowed(ctx, tx.QueryRowContext, tc.TenantID, cid, tc.ActorID, true)
		if err != nil {
			return err
		}
		if !ok {
			return ErrDenied
		}
		res, err := tx.ExecContext(ctx, `UPDATE workflows SET enabled=FALSE,archived=TRUE WHERE tenant_id=? AND community_id=? AND id=? AND version=? AND archived=FALSE`, tc.TenantID, cid, id, version)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM workflow_schedules WHERE tenant_id=? AND workflow_id=?`, tc.TenantID, id); err != nil {
			return err
		}
		return s.wakeDisabled(ctx, tx, tc.TenantID, cid, id)
	})
}

func (s *Store) wakeDisabled(ctx context.Context, tx *database.TenantTx, tid, cid, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE event_partition_locks AS p SET due_at=? WHERE p.tenant_id=? AND p.community_id=?
	AND EXISTS (SELECT 1 FROM event_outbox e WHERE e.tenant_id=p.tenant_id AND e.community_id=p.community_id AND e.asset_id=p.asset_id AND e.seq=p.head_seq AND e.workflow_id=?)`,
		s.now().UnixMilli(), tid, cid, id)
	return err
}

type source struct {
	cutoff                   int64
	kind, key                string
	apiKeyID, keyFingerprint string
	msg, revision            int64
}

type eventTx interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) (*sql.Row, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *Store) ChatBound(ctx context.Context, tx *database.TenantTx, chat *tenant.ManagedChat) error {
	_, err := s.publish(ctx, tx, *chat, source{kind: Bound, key: chat.ID}, "")
	return err
}

func (s *Store) ArchiveChanged(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, msg, revision int64, deleted bool) error {
	kind := Archived
	if deleted {
		kind = Removed
	}
	_, err := s.publish(ctx, tx, chat, source{kind: kind, key: fmt.Sprintf("%d.%d", revision, msg), msg: msg, revision: revision}, "")
	return err
}

var manualKey = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,48}$`)

func (s *Store) Start(ctx context.Context, cid, id, asset, key string) (string, error) {
	return s.start(ctx, cid, id, asset, source{kind: Manual, key: key})
}

func (s *Store) StartExternal(ctx context.Context, cid, id, asset, key, apiKeyID, keyFingerprint string) (string, error) {
	if len(key) != 40 || strings.Trim(key, "0123456789abcdef") != "" {
		return "", ErrInvalid
	}
	return s.start(ctx, cid, id, asset, source{kind: External, key: key, apiKeyID: apiKeyID, keyFingerprint: keyFingerprint})
}

func (s *Store) start(ctx context.Context, cid, id, asset string, e source) (string, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return "", err
	}
	if !manualKey.MatchString(e.key) {
		return "", ErrInvalid
	}
	e.key = tc.ActorID + "." + e.key
	var options *sql.TxOptions
	if e.kind == External && s.dialect == database.DialectMySQL {
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	var run string
	err = s.db.Scoped().WithTenantTx(ctx, options, func(tx *database.TenantTx) error {
		ok, err := memberAllowed(ctx, tx.QueryRowContext, tc.TenantID, cid, tc.ActorID, e.kind == External)
		if err != nil {
			return err
		}
		if !ok {
			return ErrDenied
		}
		row, err := tx.QueryRowContext(ctx, `SELECT id FROM managed_chats WHERE tenant_id=? AND community_id=? AND id=? AND enabled=TRUE`, tc.TenantID, cid, asset)
		if err != nil {
			return err
		}
		var confirmed string
		if err = row.Scan(&confirmed); errors.Is(err, sql.ErrNoRows) {
			return ErrMissing
		} else if err != nil {
			return err
		}
		run, err = s.publish(ctx, tx, tenant.ManagedChat{ID: confirmed, TenantID: tc.TenantID, CommunityID: cid}, e, id)
		if err == nil && run == "" {
			return ErrMissing
		}
		return err
	})
	return run, err
}

func (s *Store) publish(ctx context.Context, tx eventTx, chat tenant.ManagedChat, e source, only string) (string, error) {
	q := `SELECT id,version FROM workflows WHERE tenant_id=? AND community_id=? AND trigger_kind=? AND enabled=TRUE`
	args := []any{chat.TenantID, chat.CommunityID, e.kind}
	if businessKind(e.kind) {
		q += s.signalFilter()
		args = append(args, chat.ID, e.cutoff)
	}
	if only != "" {
		q += " AND id=?"
		args = append(args, only)
	}
	rows, err := tx.QueryContext(ctx, q+" ORDER BY id", args...)
	if err != nil {
		return "", err
	}
	type snapshot struct {
		id      string
		version int
	}
	var rules []snapshot
	for rows.Next() {
		var v snapshot
		if err := rows.Scan(&v.id, &v.version); err != nil {
			rows.Close()
			return "", err
		}
		rules = append(rules, v)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(rules) == 0 {
		return "", err
	}
	ids := []any{chat.TenantID, chat.CommunityID, chat.ID}
	insert := `INSERT INTO event_partition_locks (tenant_id,community_id,asset_id) VALUES (?,?,?)`
	if s.dialect == database.DialectMySQL {
		insert += " ON DUPLICATE KEY UPDATE asset_id=asset_id"
	} else {
		insert += " ON CONFLICT DO NOTHING"
	}
	if _, err = tx.ExecContext(ctx, insert, ids...); err != nil {
		return "", err
	}
	row, err := tx.QueryRowContext(ctx, `SELECT head_seq,tail_seq FROM event_partition_locks WHERE tenant_id=? AND community_id=? AND asset_id=?`+s.lock(), ids...)
	if err != nil {
		return "", err
	}
	var head, tail int64
	if err = row.Scan(&head, &tail); err != nil {
		return "", err
	}
	if e.kind == External {
		tc, err := tenant.RequireContext(ctx)
		if err != nil || tc.TenantID != chat.TenantID {
			return "", ErrDenied
		}
		tc.CommunityID = chat.CommunityID
		// Producer and worker take the partition before the key so that
		// rotating one key cannot deadlock an enqueue against execution.
		live, err := integrations.WorkflowKeyCurrent(ctx, tx.QueryRowContext, s.dialect, s.now, tc, e.apiKeyID, e.keyFingerprint)
		if err != nil {
			return "", err
		}
		if !live {
			return "", ErrDenied
		}
		manager, err := memberAllowed(ctx, tx.QueryRowContext, tc.TenantID, tc.CommunityID, tc.ActorID, true)
		if err != nil {
			return "", err
		}
		if !manager {
			return "", ErrDenied
		}
	}
	last := ""
	now := s.now().UnixMilli()
	for _, rule := range rules {
		row, err := tx.QueryRowContext(ctx, `SELECT public_id FROM event_outbox WHERE tenant_id=? AND asset_id=? AND workflow_id=? AND kind=? AND source_key=?`+s.lock(), chat.TenantID, chat.ID, rule.id, e.kind, e.key)
		if err != nil {
			return "", err
		}
		if err = row.Scan(&last); err == nil {
			continue
		} else if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		row, err = tx.QueryRowContext(ctx, `SELECT id FROM workflow_event_archive WHERE tenant_id=? AND asset_id=? AND workflow_id=? AND kind=? AND source_key=?`+s.lock(),
			chat.TenantID, chat.ID, rule.id, e.kind, e.key)
		if err != nil {
			return "", err
		}
		if err = row.Scan(&last); err == nil {
			continue
		} else if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		tail++
		last = database.NewUUIDv7Hex()
		_, err = tx.ExecContext(ctx, `INSERT INTO event_outbox(public_id,tenant_id,community_id,asset_id,workflow_id,version,seq,kind,source_key,message_id,revision,api_key_id,api_key_fingerprint)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''))`,
			last, chat.TenantID, chat.CommunityID, chat.ID, rule.id, rule.version, tail, e.kind, e.key, e.msg, e.revision, e.apiKeyID, e.keyFingerprint)
		if err != nil {
			return "", err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO workflow_runs(id,tenant_id,community_id,workflow_id,version,state,created_at,updated_at) VALUES(?,?,?,?,?,'queued',?,?)`,
			last, chat.TenantID, chat.CommunityID, rule.id, rule.version, now, now)
		if err != nil {
			return "", err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE event_partition_locks SET due_at=CASE WHEN tail_seq<head_seq THEN ? ELSE due_at END,tail_seq=? WHERE tenant_id=? AND community_id=? AND asset_id=?`,
		now, tail, chat.TenantID, chat.CommunityID, chat.ID)
	return last, err
}
