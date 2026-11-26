// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package wikispaces

import (
	"slices"
	"strings"
	"time"
)

// GraphItem belongs to an immutable, reviewed revision. Evidence is the
// one-based citation in that revision, including for a relation to another page.
type GraphItem struct {
	Kind     string `json:"kind"`
	Label    string `json:"label"`
	Evidence int    `json:"evidence"`
	Target   string `json:"target,omitempty"`
	Date     string `json:"date,omitempty"`
}

type GraphTopic struct {
	Slug     string         `json:"slug"`
	Channels []GraphChannel `json:"channels"`
	Events   []GraphItem    `json:"events"`
}

type GraphChannel struct {
	Citations []GraphCitation `json:"citations"`
}

type GraphCitation struct {
	Number      int    `json:"number"`
	PublishedAt int64  `json:"published_at"`
	Excerpt     string `json:"excerpt,omitempty"`
}

func normalizeGraph(in *DraftInput) error {
	if len(in.Graph) > 64 {
		return ErrInput
	}
	in.Graph = slices.Clone(in.Graph)
	seen := make(map[GraphItem]struct{}, len(in.Graph))
	for i := range in.Graph {
		item := &in.Graph[i]
		item.Label = strings.TrimSpace(item.Label)
		if !validText(item.Label, 200) || strings.ContainsAny(item.Label, "\r\n") || item.Evidence < 1 || item.Evidence > len(in.Evidence) {
			return ErrInput
		}
		switch item.Kind {
		case "relation":
			if !validSlug(item.Target) || item.Target == in.Slug || item.Date != "" {
				return ErrInput
			}
		case "event":
			date, err := time.Parse(time.DateOnly, item.Date)
			if err != nil || date.Year() < 1 || date.Format(time.DateOnly) != item.Date || item.Target != "" {
				return ErrInput
			}
		default:
			return ErrInput
		}
		if _, ok := seen[*item]; ok {
			return ErrInput
		}
		seen[*item] = struct{}{}
	}
	return nil
}

const graphItemColumns = "kind,label,evidence_ordinal,target_slug,event_date"

func (q state) revisionGraph(id string) ([]GraphItem, error) {
	rows, err := q.query("SELECT "+graphItemColumns+" FROM wiki_space_graph_items WHERE tenant_id=? AND community_id=? AND space_id=? AND revision_id=? ORDER BY ordinal", q.tid, q.cid, q.space.ID, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []GraphItem
	for rows.Next() {
		var item GraphItem
		if err = rows.Scan(&item.Kind, &item.Label, &item.Evidence, &item.Target, &item.Date); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// The caller has already selected the approved, currently eligible revisions
// in this snapshot. Both endpoints and the relation's citation must be visible.
func (q state) topicGraph(v *View, focus string) error {
	pages := make(map[string]string, len(v.Pages))
	args := []any{q.tid, q.cid, q.space.ID}
	var id string
	for _, p := range v.Pages {
		pages[p.Slug] = p.ID
		args = append(args, p.ID)
		if p.Slug == focus {
			id = p.ID
		}
	}
	if id == "" {
		return ErrNotFound
	}
	args = append(args, id, focus)
	markers := strings.TrimSuffix(strings.Repeat("?,", len(pages)), ",")
	rows, err := q.query("SELECT revision_id,"+graphItemColumns+` FROM wiki_space_graph_items
 WHERE tenant_id=? AND community_id=? AND space_id=? AND revision_id IN (`+markers+`)
 AND (revision_id=? OR (kind='relation' AND target_slug=?)) ORDER BY revision_id,ordinal`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	slugs := make(map[string]string, len(pages))
	for slug, id := range pages {
		slugs[id] = slug
	}
	topic := &GraphTopic{Slug: focus, Channels: []GraphChannel{}, Events: []GraphItem{}}
	for rows.Next() {
		var item GraphItem
		var revision string
		if err = rows.Scan(&revision, &item.Kind, &item.Label, &item.Evidence, &item.Target, &item.Date); err != nil {
			return err
		}
		switch {
		case item.Kind == "relation" && pages[item.Target] != "":
			v.Edges = append(v.Edges, Edge{From: slugs[revision], To: item.Target, Label: item.Label, Evidence: item.Evidence})
		case item.Kind == "event" && revision == id:
			topic.Events = append(topic.Events, item)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	slices.SortStableFunc(topic.Events, func(a, b GraphItem) int { return strings.Compare(a.Date, b.Date) })
	if err = q.graphCitations(id, topic); err != nil {
		return err
	}
	v.Topic = topic
	return nil
}

func (q state) graphCitations(id string, topic *GraphTopic) error {
	rows, err := q.query(`SELECT e.asset_id,e.ordinal,s.published_at,e.excerpt FROM wiki_space_evidence e
 JOIN private_knowledge_sources s ON s.tenant_id=e.tenant_id AND s.community_id=e.community_id AND s.managed_chat_id=e.asset_id AND s.telegram_message_id=e.message_id AND s.revision=e.source_revision
 WHERE e.tenant_id=? AND e.community_id=? AND e.space_id=? AND e.revision_id=? ORDER BY e.ordinal`, q.tid, q.cid, q.space.ID, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	channels := map[string]int{}
	for rows.Next() {
		var asset string
		var citation GraphCitation
		if err = rows.Scan(&asset, &citation.Number, &citation.PublishedAt, &citation.Excerpt); err != nil {
			return err
		}
		i, ok := channels[asset]
		if !ok {
			i = len(topic.Channels)
			channels[asset] = i
			topic.Channels = append(topic.Channels, GraphChannel{})
		}
		topic.Channels[i].Citations = append(topic.Channels[i].Citations, citation)
	}
	return rows.Err()
}
