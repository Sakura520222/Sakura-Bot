package wikispaces

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

func normalized(in DraftInput) (DraftInput, error) {
	in.Title = strings.TrimSpace(in.Title)
	if !validSlug(in.Slug) || !validText(in.Title, 200) || !validText(in.Markdown, 64000) || !keyPattern.MatchString(in.Key) || len(in.Evidence) < 1 || len(in.Evidence) > 64 || len(in.Links) > 64 {
		return in, ErrInput
	}
	links := make(map[string]bool, len(in.Links))
	for _, l := range in.Links {
		if !validSlug(l) || l == in.Slug || links[l] {
			return in, ErrInput
		}
		links[l] = true
	}
	refs := make([]Evidence, 0, len(in.Evidence))
	for _, r := range in.Evidence {
		r.Text = ""
		r.Label = ""
		r.URL = ""
		refs = append(refs, r)
	}
	in.Evidence = refs
	if err := normalizeGraph(&in); err != nil {
		return in, err
	}
	return in, nil
}
func (s *Store) Draft(ctx context.Context, cid, id string, input DraftInput) (v Revision, e error) {
	in, e := normalized(input)
	if e != nil {
		return v, e
	}
	raw, e := json.Marshal(in)
	if e != nil {
		return v, e
	}
	h := sha256.Sum256(raw)
	digest := hex.EncodeToString(h[:])
	links, _ := json.Marshal(in.Links)
	e = s.with(ctx, cid, id, edit, true, func(q state) error {
		if _, e := q.resolve(in.Evidence, false, s.lock()); e != nil {
			return e
		}
		var rid, oldHash, actor string
		e := q.scan(`SELECT id,input_hash,author_id FROM wiki_space_revisions WHERE tenant_id=? AND community_id=? AND space_id=? AND request_key=?`, []any{q.tid, cid, id, in.Key}, &rid, &oldHash, &actor)
		if e == nil {
			if oldHash != digest || actor != q.actor {
				return ErrConflict
			}
			v, e = q.revision(rid, false)
			return e
		}
		if !errors.Is(e, ErrNotFound) {
			return e
		}
		rid = database.NewUUIDv7Hex()
		e = q.exec(`INSERT INTO wiki_space_revisions(id,tenant_id,community_id,space_id,slug,title,markdown,links_json,state,author_id,created_ms,request_key,input_hash) VALUES(?,?,?,?,?,?,?,?,'draft',?,?,?,?)`, rid, q.tid, cid, id, in.Slug, in.Title, in.Markdown, string(links), q.actor, now(), in.Key, digest)
		if e != nil {
			return e
		}
		for i, ref := range in.Evidence {
			if e = q.exec(`INSERT INTO wiki_space_evidence(tenant_id,community_id,space_id,revision_id,ordinal,asset_id,message_id,source_revision,grant_version,source_epoch,excerpt) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, q.tid, cid, id, rid, i+1, ref.AssetID, ref.MessageID, ref.Revision, ref.GrantVersion, ref.SourceEpoch, ref.Excerpt); e != nil {
				return e
			}
		}
		for i, item := range in.Graph {
			e = q.exec(`INSERT INTO wiki_space_graph_items(tenant_id,community_id,space_id,revision_id,ordinal,evidence_ordinal,kind,label,target_slug,event_date)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, q.tid, cid, id, rid, i+1, item.Evidence, item.Kind, item.Label, item.Target, item.Date)
			if e != nil {
				return e
			}
		}
		v, e = q.revision(rid, false)
		return e
	})
	return
}
func (q state) refs(rid string) ([]Evidence, error) {
	rows, e := q.query(`SELECT asset_id,message_id,source_revision,grant_version,source_epoch,excerpt FROM wiki_space_evidence WHERE tenant_id=? AND community_id=? AND space_id=? AND revision_id=? ORDER BY ordinal`, q.tid, q.cid, q.space.ID, rid)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Evidence{}
	for rows.Next() {
		var r Evidence
		if e = rows.Scan(&r.AssetID, &r.MessageID, &r.Revision, &r.GrantVersion, &r.SourceEpoch, &r.Excerpt); e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const revisionCols = "r.id,r.slug,r.title,r.markdown,r.state,r.author_id,r.reviewer_id,r.created_ms,r.links_json"

func scanRevision(row scanner) (v Revision, e error) {
	var links string
	e = dbErr(row.Scan(&v.ID, &v.Slug, &v.Title, &v.Markdown, &v.Status, &v.AuthorID, &v.ReviewerID, &v.CreatedAt, &links))
	if e == nil {
		e = json.Unmarshal([]byte(links), &v.Links)
	}
	return
}
func (q state) revision(id string, public bool) (v Revision, e error) {
	r, e := q.row("SELECT "+revisionCols+" FROM wiki_space_revisions r WHERE r.tenant_id=? AND r.community_id=? AND r.space_id=? AND r.id=? AND "+eligible(public), q.tid, q.cid, q.space.ID, id)
	if e != nil {
		return v, e
	}
	v, e = scanRevision(r)
	if e != nil {
		return v, e
	}
	v.Evidence, e = q.refs(id)
	if e == nil {
		v.Graph, e = q.revisionGraph(id)
	}
	return
}
func (s *Store) Revisions(ctx context.Context, cid, id string) (out []Revision, e error) {
	out = []Revision{}
	e = s.with(ctx, cid, id, workbench, false, func(q state) error {
		var ids []string
		if e := scanStrings(q, `SELECT id FROM wiki_space_revisions WHERE tenant_id=? AND community_id=? AND space_id=? ORDER BY created_ms DESC,id DESC LIMIT 200`, []any{q.tid, cid, id}, &ids); e != nil {
			return e
		}
		for _, rid := range ids {
			v, e := q.revision(rid, false)
			if errors.Is(e, ErrNotFound) {
				v = Revision{ID: rid, Status: "unavailable"}
			} else if e != nil {
				return e
			}
			out = append(out, v)
		}
		return nil
	})
	return
}
func (s *Store) Review(ctx context.Context, cid, id, rid string, approve bool) error {
	return s.with(ctx, cid, id, review, true, func(q state) error {
		var status, author, reviewer string
		if e := q.scan(`SELECT state,author_id,reviewer_id FROM wiki_space_revisions WHERE tenant_id=? AND community_id=? AND space_id=? AND id=?`+s.lock(), []any{q.tid, cid, id, rid}, &status, &author, &reviewer); e != nil {
			return e
		}
		if author == q.actor {
			return ErrForbidden
		}
		next := "rejected"
		if approve {
			next = "approved"
			refs, e := q.refs(rid)
			if e != nil {
				return e
			}
			if _, e = q.resolve(refs, false, s.lock()); e != nil {
				return e
			}
		}
		if next == status && reviewer == q.actor {
			return nil
		}
		if status != "draft" {
			return ErrConflict
		}
		return q.exec(`UPDATE wiki_space_revisions SET state=?,reviewer_id=? WHERE tenant_id=? AND community_id=? AND space_id=? AND id=? AND state='draft'`, next, q.actor, q.tid, cid, id, rid)
	})
}
