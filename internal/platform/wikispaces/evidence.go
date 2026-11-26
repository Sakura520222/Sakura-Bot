package wikispaces

import (
	"context"
	"errors"
	"strings"
)

func (s *Store) Grants(ctx context.Context, cid, id string) (out []Grant, e error) {
	out = []Grant{}
	e = s.with(ctx, cid, id, workbench, false, func(q state) error {
		rows, e := q.query(`SELECT asset_id,version,enabled,public_allowed FROM wiki_publication_policies WHERE tenant_id=? AND community_id=? AND space_id=? ORDER BY asset_id`, q.tid, cid, id)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var g Grant
			if e = rows.Scan(&g.AssetID, &g.Version, &g.Enabled, &g.Public); e != nil {
				return e
			}
			out = append(out, g)
		}
		return rows.Err()
	})
	return
}
func (s *Store) SetGrant(ctx context.Context, cid, id, asset string, version int64, enabled bool) (Grant, error) {
	return s.SetSourcePolicy(ctx, cid, id, asset, version, enabled, false)
}
func (s *Store) SetSourcePolicy(ctx context.Context, cid, id, asset string, version int64, enabled, public bool) (v Grant, e error) {
	if version < 0 || asset == "" || id == "" || public && !enabled {
		return v, ErrInput
	}
	e = s.with(ctx, cid, id, manage, true, func(q state) error {
		if enabled {
			var found string
			e := q.scan(`SELECT c.id FROM managed_chats c JOIN private_knowledge_archives a ON a.tenant_id=c.tenant_id AND a.community_id=c.community_id AND a.managed_chat_id=c.id AND a.enabled=TRUE
   WHERE c.tenant_id=? AND c.community_id=? AND c.id=? AND c.enabled=TRUE AND c.chat_type='channel'`+s.lock(), []any{q.tid, cid, asset}, &found)
			if e != nil {
				return e
			}
		}
		var old Grant
		e := q.scan(`SELECT asset_id,version,enabled,public_allowed FROM wiki_publication_policies WHERE tenant_id=? AND community_id=? AND space_id=? AND asset_id=?`+s.lock(), []any{q.tid, cid, id, asset}, &old.AssetID, &old.Version, &old.Enabled, &old.Public)
		if e != nil && !errors.Is(e, ErrNotFound) {
			return e
		}
		if version != old.Version {
			return ErrConflict
		}
		v = Grant{AssetID: asset, Version: version + 1, Enabled: enabled, Public: public}
		if old.Version == 0 {
			if !enabled {
				return ErrNotFound
			}
			return q.exec(`INSERT INTO wiki_publication_policies(tenant_id,community_id,space_id,asset_id,version,enabled,public_allowed,authorized_by) VALUES(?,?,?,?,1,?,?,?)`, q.tid, cid, id, asset, enabled, public, q.actor)
		}
		if old.Enabled == enabled && old.Public == public {
			v = old
			return nil
		}
		return q.exec(`UPDATE wiki_publication_policies SET version=version+1,enabled=?,public_allowed=?,authorized_by=? WHERE tenant_id=? AND community_id=? AND space_id=? AND asset_id=?`, enabled, public, q.actor, q.tid, cid, id, asset)
	})
	return
}

// All publication paths use the same live witness. Index hits and stored excerpts
// cannot establish eligibility, including after removal and regrant of permission.
const witnessFrom = ` FROM wiki_publication_policies g
 JOIN managed_chats c ON c.tenant_id=g.tenant_id AND c.community_id=g.community_id AND c.id=g.asset_id AND c.enabled=TRUE AND c.chat_type='channel'
 JOIN private_knowledge_archives a ON a.tenant_id=g.tenant_id AND a.community_id=g.community_id AND a.managed_chat_id=g.asset_id AND a.enabled=TRUE
 JOIN private_knowledge_sources s ON s.tenant_id=g.tenant_id AND s.community_id=g.community_id AND s.managed_chat_id=g.asset_id AND s.deleted=FALSE AND s.content<>''
 JOIN assistant_source_permissions p ON p.tenant_id=s.tenant_id AND p.community_id=s.community_id AND p.managed_chat_id=s.managed_chat_id AND p.telegram_message_id=s.telegram_message_id AND p.revision=s.revision
 LEFT JOIN wiki_space_source_epochs ep ON ep.tenant_id=s.tenant_id AND ep.community_id=s.community_id AND ep.asset_id=s.managed_chat_id AND ep.message_id=s.telegram_message_id
 WHERE g.enabled=TRUE `
const witnessKey = " AND g.tenant_id=? AND g.community_id=? AND g.space_id=?"
const witnessSelect = "SELECT g.asset_id,s.telegram_message_id,s.revision,g.version,COALESCE(ep.epoch,0),s.content"

func evidenceRow(r scanner) (v Evidence, e error) {
	e = dbErr(r.Scan(&v.AssetID, &v.MessageID, &v.Revision, &v.GrantVersion, &v.SourceEpoch, &v.Text))
	return
}
func (s *Store) Sources(ctx context.Context, cid, id, asset string, limit int) (out []Evidence, e error) {
	if limit < 1 || limit > 100 || asset == "" {
		return nil, ErrInput
	}
	out = []Evidence{}
	e = s.with(ctx, cid, id, workbench, false, func(q state) error {
		rows, e := q.query(witnessSelect+witnessFrom+witnessKey+" AND g.asset_id=? ORDER BY s.published_at DESC,s.telegram_message_id DESC LIMIT ?", q.tid, cid, id, asset, limit)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			v, e := evidenceRow(rows)
			if e != nil {
				return e
			}
			out = append(out, v)
		}
		return rows.Err()
	})
	return
}
func (q state) resolve(keys []Evidence, public bool, suffix string) ([]Evidence, error) {
	if len(keys) < 1 || len(keys) > 64 {
		return nil, ErrInput
	}
	out := make([]Evidence, 0, len(keys))
	type locator struct {
		asset string
		msg   int64
	}
	seen := map[locator]bool{}
	for _, k := range keys {
		loc := locator{k.AssetID, k.MessageID}
		if k.AssetID == "" || k.MessageID <= 0 || k.Revision <= 0 || k.GrantVersion <= 0 || k.SourceEpoch < 0 || seen[loc] {
			return nil, ErrInput
		}
		seen[loc] = true
		query := witnessSelect + witnessFrom + witnessKey + " AND g.asset_id=? AND s.telegram_message_id=? AND s.revision=? AND g.version=? AND COALESCE(ep.epoch,0)=?"
		if public {
			query += " AND g.public_allowed=TRUE"
		}
		r, e := q.row(query+suffix, q.tid, q.cid, q.space.ID, k.AssetID, k.MessageID, k.Revision, k.GrantVersion, k.SourceEpoch)
		if e != nil {
			return nil, e
		}
		v, e := evidenceRow(r)
		if errors.Is(e, ErrNotFound) {
			return nil, ErrEvidence
		}
		if e != nil {
			return nil, e
		}
		if k.Excerpt != "" && (!validText(k.Excerpt, 512) || !strings.Contains(v.Text, k.Excerpt)) {
			return nil, ErrEvidence
		}
		v.Excerpt = k.Excerpt
		out = append(out, v)
	}
	return out, nil
}
func (s *Store) Resolve(ctx context.Context, cid, id string, keys []Evidence) (out []Evidence, e error) {
	e = s.with(ctx, cid, id, workbench, false, func(q state) error { var e error; out, e = q.resolve(keys, false, ""); return e })
	return
}
func (s *Store) Validate(ctx context.Context, cid, id string, keys []Evidence) error {
	_, e := s.Resolve(ctx, cid, id, keys)
	return e
}

// Correlated against the revision alias r. A missing witness hides the entire
// page, including title, counts and graph links, before the reader sees it.
func eligible(public bool) string {
	ref := " FROM wiki_space_evidence e WHERE e.tenant_id=r.tenant_id AND e.community_id=r.community_id AND e.space_id=r.space_id AND e.revision_id=r.id"
	live := witnessFrom + ` AND g.tenant_id=e.tenant_id AND g.community_id=e.community_id AND g.space_id=e.space_id AND g.asset_id=e.asset_id
 AND s.telegram_message_id=e.message_id AND s.revision=e.source_revision AND g.version=e.grant_version AND COALESCE(ep.epoch,0)=e.source_epoch`
	if public {
		live += " AND g.public_allowed=TRUE"
	}
	return "EXISTS (SELECT 1" + ref + ") AND NOT EXISTS (SELECT 1" + ref + " AND NOT EXISTS (SELECT 1" + live + "))"
}
