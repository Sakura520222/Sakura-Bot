package agentruntime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type PlanInput struct {
	Run       Run
	Policy    Policy
	Key       string
	Tools     json.RawMessage
	Messages  []llm.Message
	Authorize func(context.Context) error
}
type PlanResult struct {
	Text  string
	Calls []llm.ToolCall
}
type Planner func(context.Context, PlanInput) (PlanResult, error)
type Store struct {
	db        *database.PlatformDB
	dialect   database.Dialect
	plan      Planner
	now       func() time.Time
	plannerMu sync.Mutex
	planning  map[string]struct{}
}

func New(db *database.PlatformDB, dialect database.Dialect, plan Planner) *Store {
	return &Store{db: db, dialect: dialect, plan: plan, now: time.Now, planning: make(map[string]struct{})}
}
func (s *Store) lock() string {
	if s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}

type Policy struct {
	Version      int      `json:"version"`
	Enabled      bool     `json:"enabled"`
	Model        string   `json:"model"`
	CredentialID string   `json:"credential_id,omitempty"`
	BYOK         bool     `json:"byok"`
	MaxSteps     int      `json:"max_steps"`
	Timeout      int      `json:"timeout_seconds"`
	Tags         []string `json:"tags"`
	GrantAuthor  string   `json:"-"`
}
type Run struct {
	ID            string `json:"id"`
	TenantID      string `json:"-"`
	CommunityID   string `json:"community_id"`
	AssetID       string `json:"asset_id"`
	Actor         string `json:"actor_id"`
	Instruction   string `json:"instruction"`
	PolicyVersion int    `json:"policy_version"`
	PriceVersion  string `json:"price_version"`
	MaxSteps      int    `json:"max_steps"`
	State         string `json:"state"`
	Step          int    `json:"step"`
	Result        string `json:"result,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Deadline      int64  `json:"deadline"`
	CreatedAt     int64  `json:"created_at"`
	UpdatedAt     int64  `json:"updated_at"`
	lease         string
	available     int64
}
type Step struct {
	Number     int    `json:"number"`
	State      string `json:"state"`
	Tool       string `json:"tool"`
	Risk       int    `json:"risk"`
	Args       string `json:"arguments,omitempty"`
	Output     string `json:"output,omitempty"`
	Decision   string `json:"decision,omitempty"`
	DecidedBy  string `json:"decided_by,omitempty"`
	DecidedAt  int64  `json:"decided_at,omitempty"`
	UsageID    string `json:"usage_id,omitempty"`
	Cost       int64  `json:"cost_micros"`
	Input      int    `json:"input_tokens"`
	Completion int    `json:"output_tokens"`
}
type Draft struct {
	ID    string `json:"id"`
	Asset string `json:"asset_id"`
	Title string `json:"title"`
	Body  string `json:"body"`
}
type AuditEvent struct {
	Event   string `json:"event"`
	Actor   string `json:"actor_id"`
	Detail  string `json:"detail"`
	Created int64  `json:"created_at"`
}
type Overview struct {
	Policy       Policy       `json:"policy"`
	Runs         []Run        `json:"runs"`
	Drafts       []Draft      `json:"drafts"`
	Events       []AuditEvent `json:"events"`
	CanConfigure bool         `json:"can_configure"`
	CanApprove   bool         `json:"can_approve"`
	CanGrant     bool         `json:"can_grant"`
}
type Detail struct {
	Run            Run    `json:"run"`
	Steps          []Step `json:"steps"`
	CanApprove     bool   `json:"-"`
	LinkedTelegram bool   `json:"-"`
	TelegramURL    string `json:"telegram_url,omitempty"`
}

func (s *Store) role(ctx context.Context, tx *database.TenantTx, cid, actor string) (string, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT m.role,COALESCE(g.role,'') FROM tenant_members m
	 JOIN platform_users u ON u.id=m.user_id AND u.status='active' JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
	 JOIN communities c ON c.tenant_id=m.tenant_id AND c.id=?
	 LEFT JOIN team_community_grants g ON g.tenant_id=m.tenant_id AND g.user_id=m.user_id AND g.community_id=c.id
	 WHERE m.tenant_id=? AND m.user_id=? AND m.status='active'`+s.lock(), cid, tx.TenantID(), actor)
	if err != nil {
		return "", err
	}
	var role, grant string
	if err = row.Scan(&role, &grant); errors.Is(err, sql.ErrNoRows) {
		return "", ErrDenied
	} else if err != nil {
		return "", err
	}
	if role == tenant.RoleCommunityMember {
		role = grant
	}
	return role, nil
}
func can(role string, perm rbac.Permission, cid, tid string) bool {
	return rbac.Authorize(rbac.Subject{Authenticated: true, UserID: "verified", TenantID: tid, Roles: []string{role}}, perm, rbac.Resource{TenantID: tid, CommunityID: cid}) == nil
}
func (s *Store) memberTx(ctx context.Context, cid string, perm rbac.Permission, fn func(*database.TenantTx, tenant.Context, string) error) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	return s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		role, err := s.role(ctx, tx, cid, tc.ActorID)
		if err != nil {
			return err
		}
		if !can(role, perm, cid, tc.TenantID) {
			return ErrDenied
		}
		return fn(tx, tc, role)
	})
}
func (s *Store) policy(ctx context.Context, tx *database.TenantTx, cid string) (Policy, error) {
	p := Policy{MaxSteps: 6, Timeout: 300, Tags: []string{}}
	row, err := tx.QueryRowContext(ctx, `SELECT version,enabled,model,credential_id,max_steps,timeout_seconds,tag_grant,grant_author FROM agent_policies WHERE tenant_id=? AND community_id=?`+s.lock(), tx.TenantID(), cid)
	if err != nil {
		return p, err
	}
	var raw []byte
	if err = row.Scan(&p.Version, &p.Enabled, &p.Model, &p.CredentialID, &p.MaxSteps, &p.Timeout, &raw, &p.GrantAuthor); errors.Is(err, sql.ErrNoRows) {
		return p, nil
	} else if err != nil {
		return p, err
	}
	p.BYOK = p.CredentialID != ""
	err = json.Unmarshal(raw, &p.Tags)
	return p, err
}
func (s *Store) event(ctx context.Context, tx *database.TenantTx, cid, run, actor, kind string, detail any) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_events(id,tenant_id,community_id,run_id,event,actor_id,detail,created_at) VALUES(?,?,?,?,?,?,?,?)`, database.NewUUIDv7Hex(), tx.TenantID(), cid, run, kind, actor, string(raw), s.now().UnixMilli())
	return err
}
func (s *Store) Configure(ctx context.Context, cid string, p Policy) error {
	p.Model = strings.TrimSpace(p.Model)
	if p.Version < 0 || p.MaxSteps < 1 || p.MaxSteps > 12 || p.Timeout < 30 || p.Timeout > 1800 || len(p.Model) > 128 || p.Enabled && p.Model == "" || p.CredentialID != "" && !validID.MatchString(p.CredentialID) {
		return ErrInput
	}
	return s.memberTx(ctx, cid, rbac.PermBYOKManage, func(tx *database.TenantTx, tc tenant.Context, role string) error {
		if role != tenant.RoleTenantOwner && role != tenant.RoleTenantAdmin {
			return ErrDenied
		}
		prev, err := s.policy(ctx, tx, cid)
		if err != nil {
			return err
		}
		if p.Version != prev.Version {
			return ErrConflict
		}
		if prev.Version == 0 {
			_, err = tx.ExecContext(ctx, `INSERT INTO agent_policies(tenant_id,community_id,version,enabled,model,credential_id,max_steps,timeout_seconds,tag_grant,grant_author,updated_by)
			 VALUES(?,?,1,?,?,?,?,?,'[]','',?)`, tc.TenantID, cid, p.Enabled, p.Model, p.CredentialID, p.MaxSteps, p.Timeout, tc.ActorID)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE agent_policies SET version=version+1,enabled=?,model=?,credential_id=?,max_steps=?,timeout_seconds=?,
			 tag_grant='[]',grant_author='',updated_by=? WHERE tenant_id=? AND community_id=? AND version=?`, p.Enabled, p.Model, p.CredentialID, p.MaxSteps, p.Timeout, tc.ActorID, tc.TenantID, cid, prev.Version)
		}
		if err != nil {
			return err
		}
		return s.event(ctx, tx, cid, "", tc.ActorID, "policy_changed", map[string]any{"version": prev.Version + 1, "enabled": p.Enabled, "model": p.Model, "byok": p.CredentialID != "", "max_steps": p.MaxSteps, "timeout_seconds": p.Timeout, "tags": []string{}})
	})
}
func (s *Store) GrantTags(ctx context.Context, cid string, version int, tags []string) error {
	if len(tags) > 16 {
		return ErrInput
	}
	for i, label := range tags {
		tags[i] = cleanTag(label)
		if !validTag(tags[i]) {
			return ErrInput
		}
	}
	slices.Sort(tags)
	tags = slices.Compact(tags)
	if tags == nil {
		tags = []string{}
	}
	raw, _ := json.Marshal(tags)
	return s.memberTx(ctx, cid, rbac.PermCommunityManage, func(tx *database.TenantTx, tc tenant.Context, _ string) error {
		p, err := s.policy(ctx, tx, cid)
		if err != nil {
			return err
		}
		if !p.Enabled || p.Version != version {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE agent_policies SET version=version+1,tag_grant=?,grant_author=?,updated_by=? WHERE tenant_id=? AND community_id=? AND version=?`, string(raw), tc.ActorID, tc.ActorID, tc.TenantID, cid, version)
		if err != nil {
			return err
		}
		return s.event(ctx, tx, cid, "", tc.ActorID, "tag_grant", map[string]any{"version": version + 1, "tags": tags})
	})
}
func (s *Store) asset(ctx context.Context, tx *database.TenantTx, cid, asset string) error {
	row, err := tx.QueryRowContext(ctx, `SELECT id FROM managed_chats WHERE tenant_id=? AND community_id=? AND id=? AND enabled=TRUE`+s.lock(), tx.TenantID(), cid, asset)
	if err != nil {
		return err
	}
	var id string
	err = row.Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMissing
	}
	return err
}

const runColumns = `id,tenant_id,community_id,asset_id,actor_id,instruction,policy_version,price_version,max_steps,state,step_no,COALESCE(result,''),reason,deadline,created_at,updated_at,lease_id,available_at`

func scanRun(row interface{ Scan(...any) error }) (Run, error) {
	var r Run
	err := row.Scan(&r.ID, &r.TenantID, &r.CommunityID, &r.AssetID, &r.Actor, &r.Instruction, &r.PolicyVersion, &r.PriceVersion, &r.MaxSteps, &r.State, &r.Step, &r.Result, &r.Reason, &r.Deadline, &r.CreatedAt, &r.UpdatedAt, &r.lease, &r.available)
	return r, err
}
func (s *Store) lockedRun(ctx context.Context, tx *database.TenantTx, id string) (Run, error) {
	return s.getRun(ctx, tx, id, s.lock())
}
func (s *Store) getRun(ctx context.Context, tx *database.TenantTx, id, lock string) (Run, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT `+runColumns+` FROM agent_runs WHERE tenant_id=? AND id=?`+lock, tx.TenantID(), id)
	if err != nil {
		return Run{}, err
	}
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrMissing
	}
	return r, err
}

type StartRequest struct {
	Asset        string `json:"asset_id"`
	Instruction  string `json:"instruction"`
	Version      int    `json:"version"`
	PriceVersion string `json:"price_version"`
}

func (s *Store) Start(ctx context.Context, cid, key string, b StartRequest) (string, error) {
	if !validID.MatchString(b.Asset) || !requestKey.MatchString(key) || len(b.PriceVersion) > 32 || strings.TrimSpace(b.Instruction) == "" || len(b.Instruction) > 8192 {
		return "", ErrInput
	}
	var id string
	err := s.memberTx(ctx, cid, rbac.PermContentOperate, func(tx *database.TenantTx, tc tenant.Context, _ string) error {
		p, err := s.policy(ctx, tx, cid)
		if err != nil {
			return err
		}
		if !p.Enabled || p.Version != b.Version || (!p.BYOK && b.PriceVersion == "") {
			return ErrConflict
		}
		if err = s.asset(ctx, tx, cid, b.Asset); err != nil {
			return err
		}
		now := s.now()
		id = database.NewUUIDv7Hex()
		conflict := " ON DUPLICATE KEY UPDATE id=id"
		if s.dialect == database.DialectSQLite {
			conflict = " ON CONFLICT(tenant_id,actor_id,request_key) DO NOTHING"
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO agent_runs(id,tenant_id,community_id,asset_id,actor_id,request_key,instruction,policy_version,price_version,max_steps,state,available_at,deadline,created_at,updated_at)
		  VALUES(?,?,?,?,?,?,?,?,?,?,'queued',?,?,?,?)`+conflict, id, tc.TenantID, cid, b.Asset, tc.ActorID, key, b.Instruction, b.Version, b.PriceVersion, p.MaxSteps, now.UnixMilli(), now.Add(time.Duration(p.Timeout)*time.Second).UnixMilli(), now.UnixMilli(), now.UnixMilli())
		if err != nil {
			return err
		}
		row, err := tx.QueryRowContext(ctx, `SELECT id,community_id,asset_id,instruction,policy_version,price_version FROM agent_runs WHERE tenant_id=? AND actor_id=? AND request_key=?`, tc.TenantID, tc.ActorID, key)
		if err != nil {
			return err
		}
		var community string
		var saved StartRequest
		if err = row.Scan(&id, &community, &saved.Asset, &saved.Instruction, &saved.Version, &saved.PriceVersion); err != nil {
			return err
		}
		if saved != b || community != cid {
			return ErrConflict
		}
		return nil
	})
	return id, err
}
func (s *Store) Overview(ctx context.Context, cid string) (Overview, error) {
	o := Overview{Runs: []Run{}, Drafts: []Draft{}, Events: []AuditEvent{}}
	err := s.memberTx(ctx, cid, rbac.PermContentOperate, func(tx *database.TenantTx, tc tenant.Context, role string) error {
		p, err := s.policy(ctx, tx, cid)
		if err != nil {
			return err
		}
		o.CanConfigure = role == tenant.RoleTenantOwner || role == tenant.RoleTenantAdmin
		o.CanApprove = can(role, rbac.PermApprovalL3, cid, tc.TenantID)
		o.CanGrant = can(role, rbac.PermCommunityManage, cid, tc.TenantID)
		if !o.CanConfigure {
			p.CredentialID = ""
		}
		o.Policy = p
		if o.CanApprove {
			rows, err := tx.QueryContext(ctx, `SELECT event,actor_id,detail,created_at FROM agent_events WHERE tenant_id=? AND community_id=? ORDER BY created_at DESC,id DESC LIMIT 20`, tc.TenantID, cid)
			if err != nil {
				return err
			}
			for rows.Next() {
				var e AuditEvent
				if err := rows.Scan(&e.Event, &e.Actor, &e.Detail, &e.Created); err != nil {
					rows.Close()
					return err
				}
				o.Events = append(o.Events, e)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+strings.Replace(runColumns, "COALESCE(result,'')", "''", 1)+` FROM agent_runs WHERE tenant_id=? AND community_id=? AND (actor_id=? OR ?=TRUE) ORDER BY created_at DESC,id DESC LIMIT 30`, tc.TenantID, cid, tc.ActorID, o.CanApprove)
		if err != nil {
			return err
		}
		for rows.Next() {
			r, err := scanRun(rows)
			if err != nil {
				rows.Close()
				return err
			}
			r.Result = ""
			o.Runs = append(o.Runs, r)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, `SELECT d.id,d.asset_id,d.title,d.body FROM agent_drafts d JOIN managed_chats c ON c.id=d.asset_id AND c.tenant_id=d.tenant_id AND c.community_id=d.community_id WHERE d.tenant_id=? AND d.community_id=? AND c.enabled=TRUE ORDER BY d.created_at DESC,d.id DESC LIMIT 30`, tc.TenantID, cid)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d Draft
			if err := rows.Scan(&d.ID, &d.Asset, &d.Title, &d.Body); err != nil {
				return err
			}
			o.Drafts = append(o.Drafts, d)
		}
		return rows.Err()
	})
	return o, err
}

func (s *Store) history(ctx context.Context, tx *database.TenantTx, r Run) ([]Step, error) {
	rows, err := tx.QueryContext(ctx, `SELECT s.step_no,s.state,s.tool_name,s.risk,COALESCE(s.arguments,''),COALESCE(s.output,''),s.decision,s.decided_by,s.decided_at,
		COALESCE(u.public_id,''),COALESCE(u.total_cost_micros,0),COALESCE(u.input_tokens,0),COALESCE(u.output_tokens,0)
		FROM agent_steps s LEFT JOIN ai_usage_records u ON u.tenant_id=s.tenant_id AND u.idempotency_key=s.inference_key
		WHERE s.tenant_id=? AND s.run_id=? ORDER BY s.step_no`, r.TenantID, r.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Step{}
	for rows.Next() {
		var v Step
		if err = rows.Scan(&v.Number, &v.State, &v.Tool, &v.Risk, &v.Args, &v.Output, &v.Decision, &v.DecidedBy, &v.DecidedAt, &v.UsageID, &v.Cost, &v.Input, &v.Completion); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) Detail(ctx context.Context, cid, id string) (Detail, error) {
	var d Detail
	err := s.memberTx(ctx, cid, rbac.PermContentOperate, func(tx *database.TenantTx, tc tenant.Context, role string) error {
		r, err := s.getRun(ctx, tx, id, "")
		if err != nil {
			return err
		}
		if r.CommunityID != cid || r.Actor != tc.ActorID && !can(role, rbac.PermApprovalL3, cid, tc.TenantID) {
			return ErrMissing
		}
		d.Run = r
		d.CanApprove = can(role, rbac.PermApprovalL3, cid, tc.TenantID)
		if d.CanApprove && r.State == "approval" {
			row, err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tenant_members m JOIN user_identities i ON i.user_id=m.user_id AND i.provider='telegram_oidc' WHERE m.tenant_id=? AND m.user_id=? AND m.status='active')`, tc.TenantID, tc.ActorID)
			if err != nil {
				return err
			}
			if err = row.Scan(&d.LinkedTelegram); err != nil {
				return err
			}
		}
		d.Steps, err = s.history(ctx, tx, r)
		return err
	})
	return d, err
}
