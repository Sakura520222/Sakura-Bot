// Package wikispaces manages tenant-scoped Wiki editorial and publication records.
package wikispaces

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rolegrants"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/go-sql-driver/mysql"
)

var (
	ErrNotFound  = errors.New("wiki space resource not found")
	ErrForbidden = errors.New("wiki permission required")
	ErrConflict  = errors.New("wiki version conflict")
	ErrInput     = errors.New("invalid wiki input")
	ErrEvidence  = errors.New("wiki source authorization or revision changed")
	slugPattern  = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")
	keyPattern   = regexp.MustCompile("^[A-Za-z0-9_.:/-]{1,112}$")
)

type Space struct {
	ID            string `json:"id,omitempty"`
	TenantID      string `json:"tenant_id,omitempty"`
	CommunityID   string `json:"community_id,omitempty"`
	Slug          string `json:"slug"`
	Name          string `json:"name"`
	Current       string `json:"current,omitempty"`
	PublicCurrent string `json:"public_current,omitempty"`
	Enabled       bool   `json:"enabled"`
	Version       int64  `json:"version"`
}
type Grant struct {
	AssetID string `json:"asset_id"`
	Version int64  `json:"version"`
	Enabled bool   `json:"enabled"`
	Public  bool   `json:"public"`
}
type Evidence struct {
	AssetID      string `json:"asset_id,omitempty"`
	MessageID    int64  `json:"message_id,omitempty"`
	Revision     int64  `json:"revision,omitempty"`
	GrantVersion int64  `json:"grant_version,omitempty"`
	SourceEpoch  int64  `json:"source_epoch,omitempty"`
	Text         string `json:"text,omitempty"`
	Excerpt      string `json:"excerpt,omitempty"`
	Label        string `json:"label,omitempty"`
	URL          string `json:"url,omitempty"`
}
type DraftInput struct {
	Slug     string      `json:"slug"`
	Title    string      `json:"title"`
	Markdown string      `json:"markdown"`
	Key      string      `json:"key"`
	Evidence []Evidence  `json:"evidence"`
	Links    []string    `json:"links"`
	Graph    []GraphItem `json:"graph,omitempty"`
}
type Revision struct {
	ID         string      `json:"id,omitempty"`
	Slug       string      `json:"slug,omitempty"`
	Title      string      `json:"title,omitempty"`
	Markdown   string      `json:"markdown,omitempty"`
	Status     string      `json:"status,omitempty"`
	AuthorID   string      `json:"author_id,omitempty"`
	ReviewerID string      `json:"reviewer_id,omitempty"`
	Evidence   []Evidence  `json:"evidence"`
	Links      []string    `json:"links"`
	Graph      []GraphItem `json:"graph,omitempty"`
	CreatedAt  int64       `json:"created_at,omitempty"`
}
type Publication struct {
	ID        string `json:"id"`
	Previous  string `json:"previous,omitempty"`
	Action    string `json:"action,omitempty"`
	CreatedAt int64  `json:"created_at"`
}
type Edge struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Label    string `json:"label,omitempty"`
	Evidence int    `json:"evidence,omitempty"`
}
type View struct {
	Space       Space       `json:"space"`
	Publication Publication `json:"publication"`
	Pages       []Revision  `json:"pages"`
	Edges       []Edge      `json:"edges"`
	Topic       *GraphTopic `json:"topic,omitempty"`
}
type Store struct {
	grants *rolegrants.Store
	db     *database.PlatformDB
	d      database.Dialect
	bill   *billing.Service
}

func New(db *database.PlatformDB, d database.Dialect, bill *billing.Service) *Store {
	return &Store{db: db, d: d, bill: bill}
}

// WithBusinessRoles connects only editorial work, keeping publication and
// domain ownership on their original explicit membership checks.
func (s *Store) WithBusinessRoles(grants *rolegrants.Store) *Store {
	clone := *s
	clone.grants = grants
	return &clone
}
func (s *Store) lock() string {
	if s.d == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}
func validSlug(v string) bool { return len(v) <= 64 && slugPattern.MatchString(v) }
func validText(v string, n int) bool {
	return strings.TrimSpace(v) != "" && utf8.ValidString(v) && utf8.RuneCountInString(v) <= n
}
func dbErr(e error) error {
	var m *mysql.MySQLError
	switch {
	case e == nil:
		return nil
	case errors.Is(e, sql.ErrNoRows):
		return ErrNotFound
	case errors.As(e, &m) && m.Number == 1062, strings.Contains(e.Error(), "UNIQUE constraint failed"):
		return ErrConflict
	default:
		return e
	}
}

type access int

const (
	read access = iota
	edit
	review
	manage
	workbench
)

func manager(role string) bool {
	return role == tenant.RoleTenantOwner || role == tenant.RoleTenantAdmin || role == tenant.RoleCommunityAdmin
}
func permits(role string, op access) bool {
	if manager(role) {
		return true
	}
	if op == read || op == workbench {
		return role == tenant.RoleModerator || role == tenant.RoleOperator
	}
	return op == review && role == tenant.RoleModerator || op == edit && role == tenant.RoleOperator
}

type state struct {
	*database.TenantTx
	ctx                   context.Context
	tid, cid, actor, role string
	space                 Space
	editorial             bool
}

func (q state) row(query string, args ...any) (*sql.Row, error) {
	return q.QueryRowContext(q.ctx, query, args...)
}
func (q state) query(query string, args ...any) (*sql.Rows, error) {
	return q.QueryContext(q.ctx, query, args...)
}
func (q state) exec(query string, args ...any) error {
	_, e := q.ExecContext(q.ctx, query, args...)
	return dbErr(e)
}
func (q state) scan(query string, args []any, dest ...any) error {
	r, e := q.row(query, args...)
	if e != nil {
		return e
	}
	return dbErr(r.Scan(dest...))
}

const membership = `SELECT m.role,COALESCE(g.role,'') FROM tenant_members m
 JOIN platform_users u ON u.id=m.user_id AND u.status='active' JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
 JOIN communities c ON c.tenant_id=m.tenant_id AND c.id=?
 LEFT JOIN team_community_grants g ON g.tenant_id=m.tenant_id AND g.community_id=c.id AND g.user_id=m.user_id
 WHERE m.tenant_id=? AND m.user_id=? AND m.status='active'`

func (q state) membership(uid, suffix string) (string, error) {
	var role, grant string
	e := q.scan(membership+suffix, []any{q.cid, q.tid, uid}, &role, &grant)
	if errors.Is(e, ErrNotFound) {
		return "", ErrForbidden
	}
	if e != nil {
		return "", e
	}
	if role == tenant.RoleCommunityMember {
		role = grant
	}
	if role == "" {
		return "", ErrForbidden
	}
	return role, nil
}

const spaceCols = "id,tenant_id,community_id,slug,name,current_publication,public_current,enabled,version"

type scanner interface{ Scan(...any) error }

func scanSpace(r scanner) (Space, error) {
	var v Space
	e := r.Scan(&v.ID, &v.TenantID, &v.CommunityID, &v.Slug, &v.Name, &v.Current, &v.PublicCurrent, &v.Enabled, &v.Version)
	return v, dbErr(e)
}
func (q state) loadSpace(id, suffix string) (Space, error) {
	r, e := q.row("SELECT "+spaceCols+" FROM wiki_spaces WHERE tenant_id=? AND community_id=? AND id=? AND deleted=FALSE"+suffix, q.tid, q.cid, id)
	if e != nil {
		return Space{}, e
	}
	return scanSpace(r)
}
func (s *Store) with(ctx context.Context, cid, id string, op access, mutation bool, fn func(state) error) error {
	tc, e := tenant.RequireContext(ctx)
	if e != nil || tc.ActorID == "" || cid == "" {
		return ErrForbidden
	}
	var opts *sql.TxOptions
	if !mutation {
		opts = s.readOpts()
	}
	return s.db.Scoped().WithTenantTx(ctx, opts, func(tx *database.TenantTx) error {
		q := state{TenantTx: tx, ctx: ctx, tid: tc.TenantID, cid: cid, actor: tc.ActorID}
		suffix := ""
		if mutation {
			suffix = s.lock()
		}
		role, e := q.membership(tc.ActorID, suffix)
		if e != nil {
			return e
		}
		q.role = role
		if id != "" {
			q.space, e = q.loadSpace(id, suffix)
			if e != nil {
				return e
			}
		}
		if !permits(role, op) && s.grants != nil && op != manage {
			switch op {
			case edit:
				q.editorial, e = s.grants.InTenantTx(ctx, tx, cid, rolegrants.WikiEdit, mutation)
			case review:
				q.editorial, e = s.grants.InTenantTx(ctx, tx, cid, rolegrants.WikiReview, mutation)
			case workbench, read:
				q.editorial, e = s.grants.InTenantTx(ctx, tx, cid, rolegrants.WikiEdit, mutation)
				if e == nil && !q.editorial {
					q.editorial, e = s.grants.InTenantTx(ctx, tx, cid, rolegrants.WikiReview, mutation)
				}
			}
			if e != nil {
				return e
			}
		}
		if !permits(role, op) && !q.editorial {
			if op != read {
				return ErrForbidden
			}
			if id != "" {
				var allowed int
				e = q.scan(`SELECT COUNT(*) FROM wiki_space_readers WHERE tenant_id=? AND community_id=? AND space_id=? AND user_id=?`, []any{q.tid, cid, id, q.actor}, &allowed)
				if e != nil {
					return e
				}
				if allowed != 1 {
					return ErrForbidden
				}
			}
		}
		return fn(q)
	})
}
func (s *Store) List(ctx context.Context, cid string) (out []Space, e error) {
	out = []Space{}
	e = s.with(ctx, cid, "", read, false, func(q state) error {
		sql := "SELECT " + spaceCols + " FROM wiki_spaces w WHERE w.tenant_id=? AND w.community_id=? AND w.deleted=FALSE"
		args := []any{q.tid, cid}
		if !permits(q.role, read) && !q.editorial {
			sql += " AND EXISTS (SELECT 1 FROM wiki_space_readers rd WHERE rd.tenant_id=w.tenant_id AND rd.community_id=w.community_id AND rd.space_id=w.id AND rd.user_id=?)"
			args = append(args, q.actor)
		}
		rows, e := q.query(sql+" ORDER BY w.slug", args...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			v, e := scanSpace(rows)
			if e != nil {
				return e
			}
			out = append(out, v)
		}
		return rows.Err()
	})
	return
}
func (s *Store) Get(ctx context.Context, cid, id string) (v Space, e error) {
	e = s.with(ctx, cid, id, read, false, func(q state) error {
		if id == "" {
			return ErrNotFound
		}
		v = q.space
		return nil
	})
	return
}
func (s *Store) Create(ctx context.Context, cid, slug, name string) (v Space, e error) {
	name = strings.TrimSpace(name)
	if !validSlug(slug) || !validText(name, 128) {
		return v, ErrInput
	}
	e = s.with(ctx, cid, "", manage, true, func(q state) error {
		if e := s.bill.AdmitWikiSpace(ctx, q.TenantTx); e != nil {
			return e
		}
		v = Space{ID: database.NewUUIDv7Hex(), TenantID: q.tid, CommunityID: cid, Slug: slug, Name: name, Version: 1}
		if e := q.exec(`INSERT INTO wiki_space_slugs(slug,tenant_id,community_id,space_id) VALUES(?,?,?,?)`, slug, q.tid, cid, v.ID); e != nil {
			return e
		}
		return q.exec(`INSERT INTO wiki_spaces(id,tenant_id,community_id,slug,name,enabled,deleted,version) VALUES(?,?,?,?,?,FALSE,FALSE,1)`, v.ID, q.tid, cid, slug, name)
	})
	return
}
func (s *Store) Update(ctx context.Context, cid, id string, version int64, name string, enabled bool) (v Space, e error) {
	name = strings.TrimSpace(name)
	if !validText(name, 128) {
		return v, ErrInput
	}
	e = s.with(ctx, cid, id, manage, true, func(q state) error {
		if q.space.Version != version || version < 1 {
			return ErrConflict
		}
		e := q.exec(`UPDATE wiki_spaces SET name=?,enabled=?,public_current=CASE WHEN ? THEN public_current ELSE '' END,version=version+1 WHERE tenant_id=? AND community_id=? AND id=?`, name, enabled, enabled, q.tid, cid, id)
		if e != nil {
			return e
		}
		v, e = q.loadSpace(id, "")
		return e
	})
	return
}
func (s *Store) Delete(ctx context.Context, cid, id string, version int64) error {
	return s.with(ctx, cid, id, manage, true, func(q state) error {
		if version < 1 || q.space.Version != version {
			return ErrConflict
		}
		if e := q.exec(`UPDATE wiki_space_slugs SET retired=TRUE WHERE tenant_id=? AND community_id=? AND space_id=?`, q.tid, cid, id); e != nil {
			return e
		}
		return q.exec(`DELETE FROM wiki_spaces WHERE tenant_id=? AND community_id=? AND id=?`, q.tid, cid, id)
	})
}
func (s *Store) Readers(ctx context.Context, cid, id string) (out []string, e error) {
	out = []string{}
	e = s.with(ctx, cid, id, manage, false, func(q state) error {
		return scanStrings(q, `SELECT user_id FROM wiki_space_readers WHERE tenant_id=? AND community_id=? AND space_id=? ORDER BY user_id`, []any{q.tid, cid, id}, &out)
	})
	return
}
func (s *Store) SetReader(ctx context.Context, cid, id, uid string, enabled bool) error {
	return s.with(ctx, cid, id, manage, true, func(q state) error {
		if uid == "" {
			return ErrInput
		}
		if enabled {
			if _, e := q.membership(uid, s.lock()); e != nil {
				return e
			}
		}
		if e := q.exec(`DELETE FROM wiki_space_readers WHERE tenant_id=? AND community_id=? AND space_id=? AND user_id=?`, q.tid, cid, id, uid); e != nil {
			return e
		}
		if !enabled {
			return nil
		}
		return q.exec(`INSERT INTO wiki_space_readers(tenant_id,community_id,space_id,user_id) VALUES(?,?,?,?)`, q.tid, cid, id, uid)
	})
}
func scanStrings(q state, query string, args []any, out *[]string) error {
	rows, e := q.query(query, args...)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if e = rows.Scan(&v); e != nil {
			return e
		}
		*out = append(*out, v)
	}
	return rows.Err()
}
func now() int64 { return time.Now().UTC().UnixMilli() }

func (s *Store) CanManage(ctx context.Context, cid, id string) error {
	if id == "" {
		return ErrNotFound
	}
	return s.with(ctx, cid, id, manage, false, func(state) error { return nil })
}
func (s *Store) CanManageDomain(ctx context.Context, cid, id string) error {
	if id == "" {
		return ErrNotFound
	}
	return s.with(ctx, cid, id, manage, false, func(q state) error {
		if q.role != tenant.RoleTenantOwner && q.role != tenant.RoleTenantAdmin {
			return ErrForbidden
		}
		return nil
	})
}
