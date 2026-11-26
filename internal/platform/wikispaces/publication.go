package wikispaces

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const pubCols = "id,previous_id,action,created_ms"

func scanPub(row scanner) (p Publication, e error) {
	e = dbErr(row.Scan(&p.ID, &p.Previous, &p.Action, &p.CreatedAt))
	return
}
func (q state) pub(id string) (p Publication, e error) {
	r, e := q.row("SELECT "+pubCols+" FROM wiki_space_publications WHERE tenant_id=? AND community_id=? AND space_id=? AND id=?", q.tid, q.cid, q.space.ID, id)
	if e != nil {
		return p, e
	}
	return scanPub(r)
}
func (s *Store) History(ctx context.Context, cid, id string) (out []Publication, e error) {
	out = []Publication{}
	e = s.with(ctx, cid, id, workbench, false, func(q state) error {
		rows, e := q.query("SELECT "+pubCols+" FROM wiki_space_publications WHERE tenant_id=? AND community_id=? AND space_id=? ORDER BY created_ms DESC,id DESC LIMIT 200", q.tid, cid, id)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			p, e := scanPub(rows)
			if e != nil {
				return e
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	return
}
func (q state) manifest(id string) (out []string, e error) {
	e = scanStrings(q, `SELECT revision_id FROM wiki_space_manifest WHERE tenant_id=? AND community_id=? AND space_id=? AND publication_id=? ORDER BY slug`, []any{q.tid, q.cid, q.space.ID, id}, &out)
	return
}
func (s *Store) publish(ctx context.Context, cid, id string, version int64, rids []string, action, prior string) (p Publication, e error) {
	e = s.with(ctx, cid, id, manage, true, func(q state) error {
		if version < 1 || q.space.Version != version {
			return ErrConflict
		}
		if action == "rollback" {
			old, e := q.pub(prior)
			if e != nil {
				return e
			}
			if old.Action == "withdraw" {
				return ErrConflict
			}
			rids, e = q.manifest(prior)
			if e != nil {
				return e
			}
		}
		if action != "withdraw" && (len(rids) < 1 || len(rids) > 200) {
			return ErrInput
		}
		pages := map[string]string{}
		for _, rid := range rids {
			var slug, st string
			if e := q.scan(`SELECT slug,state FROM wiki_space_revisions WHERE tenant_id=? AND community_id=? AND space_id=? AND id=?`+s.lock(), []any{q.tid, cid, id, rid}, &slug, &st); e != nil {
				return e
			}
			if st != "approved" || pages[slug] != "" {
				return ErrConflict
			}
			refs, e := q.refs(rid)
			if e != nil {
				return e
			}
			if _, e = q.resolve(refs, q.space.Enabled, s.lock()); e != nil {
				return e
			}
			pages[slug] = rid
		}
		p = Publication{ID: database.NewUUIDv7Hex(), Previous: q.space.Current, Action: action, CreatedAt: now()}
		if e := q.exec(`INSERT INTO wiki_space_publications(id,tenant_id,community_id,space_id,previous_id,action,created_ms,actor_id) VALUES(?,?,?,?,?,?,?,?)`, p.ID, q.tid, cid, id, p.Previous, action, p.CreatedAt, q.actor); e != nil {
			return e
		}
		for slug, rid := range pages {
			if e := q.exec(`INSERT INTO wiki_space_manifest(tenant_id,community_id,space_id,publication_id,slug,revision_id) VALUES(?,?,?,?,?,?)`, q.tid, cid, id, p.ID, slug, rid); e != nil {
				return e
			}
		}
		current, pub := p.ID, ""
		if q.space.Enabled {
			pub = p.ID
		}
		if action == "withdraw" {
			current = ""
			pub = ""
		}
		return q.exec(`UPDATE wiki_spaces SET current_publication=?,public_current=?,version=version+1 WHERE tenant_id=? AND community_id=? AND id=?`, current, pub, q.tid, cid, id)
	})
	return
}
func (s *Store) Publish(ctx context.Context, cid, id string, version int64, rids []string) (Publication, error) {
	return s.publish(ctx, cid, id, version, rids, "publish", "")
}
func (s *Store) Rollback(ctx context.Context, cid, id, pub string, version int64) (Publication, error) {
	return s.publish(ctx, cid, id, version, nil, "rollback", pub)
}
func (s *Store) Withdraw(ctx context.Context, cid, id string, version int64) error {
	_, e := s.publish(ctx, cid, id, version, nil, "withdraw", "")
	return e
}

type ReadOptions struct{ Mode, Slug, Query string }

func (q state) view(public bool, opts ReadOptions) (v View, e error) {
	pointer := q.space.Current
	if public {
		pointer = q.space.PublicCurrent
	}
	if pointer == "" {
		return v, ErrNotFound
	}
	v.Space = q.space
	v.Publication, e = q.pub(pointer)
	if e != nil {
		return v, e
	}
	body, links := "''", "'[]'"
	var args []any
	switch opts.Mode {
	case "":
		body, links = "r.markdown", "r.links_json"
	case "index", "search":
	case "graph":
		if opts.Slug != "" && !validSlug(opts.Slug) {
			return v, ErrNotFound
		}
		links = "r.links_json"
	case "page":
		if !validSlug(opts.Slug) {
			return v, ErrNotFound
		}
		body = "CASE WHEN r.slug=? THEN r.markdown ELSE '' END"
		links = "CASE WHEN r.slug=? THEN r.links_json ELSE '[]' END"
		args = append(args, opts.Slug, opts.Slug)
	default:
		return v, ErrInput
	}
	query := "SELECT r.id,r.slug,r.title," + body + ",r.state,'','',r.created_ms," + links + ` FROM wiki_space_manifest m JOIN wiki_space_revisions r ON r.id=m.revision_id AND r.space_id=m.space_id AND r.tenant_id=m.tenant_id AND r.community_id=m.community_id AND r.slug=m.slug AND r.state='approved'
 WHERE m.tenant_id=? AND m.community_id=? AND m.space_id=? AND m.publication_id=? AND ` + eligible(public)
	args = append(args, q.tid, q.cid, q.space.ID, pointer)
	if opts.Mode == "search" {
		if len(opts.Query) > 512 {
			return v, ErrInput
		}
		term := strings.TrimSpace(opts.Query)
		if term != "" {
			query += " AND (INSTR(LOWER(r.title),LOWER(?))>0 OR INSTR(LOWER(r.markdown),LOWER(?))>0)"
			args = append(args, term, term)
		}
	}
	rows, e := q.query(query+" ORDER BY m.slug", args...)
	if e != nil {
		return v, e
	}
	v.Pages = []Revision{}
	v.Edges = []Edge{}
	visible := map[string]bool{}
	for rows.Next() {
		p, e := scanRevision(rows)
		if e != nil {
			rows.Close()
			return v, e
		}
		visible[p.Slug] = true
		v.Pages = append(v.Pages, p)
	}
	if e = errors.Join(rows.Err(), rows.Close()); e != nil {
		return v, e
	}
	if opts.Mode == "page" && !visible[opts.Slug] {
		return v, ErrNotFound
	}
	if opts.Mode == "" || opts.Mode == "page" {
		if e = q.loadCitations(v.Pages, opts.Slug); e != nil {
			return v, e
		}
	}
	if opts.Mode == "graph" && visible[opts.Slug] {
		if e = q.topicGraph(&v, opts.Slug); e != nil {
			return v, e
		}
	}
	for i := range v.Pages {
		p := &v.Pages[i]
		links := []string{}
		for _, dst := range p.Links {
			if visible[dst] {
				links = append(links, dst)
				if v.Topic == nil || p.Slug == v.Topic.Slug || dst == v.Topic.Slug {
					v.Edges = append(v.Edges, Edge{From: p.Slug, To: dst})
				}
			}
		}
		p.Links = links
		p.ID = ""
	}
	if public {
		v.Space.ID, v.Space.TenantID, v.Space.CommunityID = "", "", ""
		v.Space.Current = v.Space.PublicCurrent
		v.Publication.Previous = ""
	}
	return v, nil
}

// Publications expose only human-reviewed excerpts. The IN list is derived
// exclusively from the visible revisions within this same database snapshot.
func (q state) loadCitations(pages []Revision, slug string) error {
	positions := map[string]int{}
	args := []any{q.tid, q.cid, q.space.ID}
	for i, p := range pages {
		if slug == "" || p.Slug == slug {
			positions[p.ID] = i
			args = append(args, p.ID)
		}
	}
	if len(positions) == 0 {
		return nil
	}
	markers := strings.TrimSuffix(strings.Repeat("?,", len(positions)), ",")
	rows, e := q.query("SELECT revision_id,ordinal,excerpt FROM wiki_space_evidence WHERE tenant_id=? AND community_id=? AND space_id=? AND revision_id IN ("+markers+") ORDER BY revision_id,ordinal", args...)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var id, excerpt string
		var ordinal int
		if e = rows.Scan(&id, &ordinal, &excerpt); e != nil {
			return e
		}
		num := strconv.Itoa(ordinal)
		i := positions[id]
		pages[i].Evidence = append(pages[i].Evidence, Evidence{Excerpt: excerpt, Label: "[" + num + "]", URL: "#source-" + num})
	}
	return rows.Err()
}
func (s *Store) Private(ctx context.Context, cid, id string) (v View, e error) {
	return s.PrivateRead(ctx, cid, id, ReadOptions{})
}
func (s *Store) PrivateRead(ctx context.Context, cid, id string, opts ReadOptions) (v View, e error) {
	e = s.with(ctx, cid, id, read, false, func(q state) error { var e error; v, e = q.view(false, opts); return e })
	return
}
func (s *Store) readOpts() *sql.TxOptions {
	if s.d == database.DialectMySQL {
		return &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	}
	return nil
}
func (s *Store) Public(ctx context.Context, slug string) (v View, e error) {
	return s.PublicRead(ctx, slug, ReadOptions{})
}
func (s *Store) PublicRead(ctx context.Context, slug string, opts ReadOptions) (v View, e error) {
	if !validSlug(slug) {
		return v, ErrNotFound
	}
	// Global lookup routes an anonymous URL to scope IDs only; all content is read
	// again through the active tenant and its own current publication.
	var tid, cid, id string
	e = s.db.Raw().QueryRowContext(ctx, `SELECT w.tenant_id,w.community_id,w.id FROM wiki_spaces w JOIN tenants t ON t.id=w.tenant_id AND t.status='active' WHERE w.slug=? AND w.deleted=FALSE AND w.enabled=TRUE AND w.public_current<>''`, slug).Scan(&tid, &cid, &id)
	if e != nil {
		return v, dbErr(e)
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid, CommunityID: cid})
	e = s.db.Scoped().WithTenantTx(ctx, s.readOpts(), func(tx *database.TenantTx) error {
		q := state{TenantTx: tx, ctx: ctx, tid: tid, cid: cid}
		r, e := q.row("SELECT "+spaceCols+` FROM wiki_spaces w WHERE w.tenant_id=? AND w.community_id=? AND w.id=? AND w.slug=? AND w.enabled=TRUE AND w.deleted=FALSE AND EXISTS(SELECT 1 FROM tenants t WHERE t.id=w.tenant_id AND t.status='active')`, tid, cid, id, slug)
		if e != nil {
			return e
		}
		q.space, e = scanSpace(r)
		if e != nil {
			return e
		}
		v, e = q.view(true, opts)
		return e
	})
	return
}
