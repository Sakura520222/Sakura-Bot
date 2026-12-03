// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/go-sql-driver/mysql"
)

type ActivityCounts struct {
	ArchivedMessages int64 `json:"archived_messages"`
	Summaries        int64 `json:"summaries"`
	Delivered        int64 `json:"delivered"`
	Intercepted      int64 `json:"intercepted"`
}

type ActivityDay struct {
	Date string `json:"date"`
	ActivityCounts
}

type CommunityActivity struct {
	CommunityID string `json:"community_id"`
	ActivityCounts
}

type ActivityReport struct {
	From        string              `json:"from"`
	Through     string              `json:"through"`
	Total       ActivityCounts      `json:"total"`
	Daily       []ActivityDay       `json:"daily"`
	ByCommunity []CommunityActivity `json:"by_community"`
}

type activityKind int

const (
	activityArchived activityKind = iota
	activitySummary
	activityDelivered
	activityIntercepted
)

func (c *ActivityCounts) add(kind activityKind, count int64) {
	switch kind {
	case activityArchived:
		c.ArchivedMessages += count
	case activitySummary:
		c.Summaries += count
	case activityDelivered:
		c.Delivered += count
	case activityIntercepted:
		c.Intercepted += count
	}
}

// Activity aggregates retained records within community IDs already authorized
// for the current actor. All four sources use the same tenant and UTC interval.
func (r *Repository) Activity(ctx context.Context, scope []tenant.Community, days int, now time.Time) (ActivityReport, error) {
	tid, err := r.scoped.TenantID(ctx)
	if err != nil {
		return ActivityReport{}, err
	}
	if days < 1 || days > 90 {
		return ActivityReport{}, fmt.Errorf("invalid activity report interval")
	}
	today := now.UTC().Truncate(24 * time.Hour)
	since, end := today.AddDate(0, 0, 1-days), today.AddDate(0, 0, 1)
	out := ActivityReport{
		From: since.Format(time.DateOnly), Through: today.Format(time.DateOnly),
		Daily: make([]ActivityDay, days), ByCommunity: make([]CommunityActivity, len(scope)),
	}
	for i := range out.Daily {
		out.Daily[i].Date = since.AddDate(0, 0, i).Format(time.DateOnly)
	}
	if len(scope) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(scope)+13)
	args = append(args, tid)
	communityPositions := make(map[string]int, len(scope))
	for i, community := range scope {
		if community.TenantID != tid {
			return ActivityReport{}, fmt.Errorf("activity scope is outside the current tenant")
		}
		if _, duplicate := communityPositions[community.ID]; duplicate {
			return ActivityReport{}, fmt.Errorf("duplicate activity scope")
		}
		communityPositions[community.ID] = i
		out.ByCommunity[i].CommunityID = community.ID
		args = append(args, community.ID)
	}
	args = append(args,
		tid, since.Unix(), end.Unix(),
		tid, since.UnixMilli(), end.UnixMilli(),
		tid, since.Unix(), end.Unix(),
	)
	slots := strings.TrimSuffix(strings.Repeat("?,", len(scope)), ",")
	managedCounts := fmt.Sprintf(`
		WITH report_scope AS (SELECT id FROM communities WHERE tenant_id=? AND id IN (%s))
		SELECT 0, a.community_id, a.published_at DIV 86400 AS bucket, COUNT(*)
		  FROM private_knowledge_sources a JOIN report_scope p ON p.id=a.community_id
		 WHERE a.tenant_id=? AND a.published_at>=? AND a.published_at<? AND a.deleted=FALSE
		 GROUP BY a.community_id, bucket
		UNION ALL
		SELECT 2, f.community_id, f.target_applied_at DIV 86400000 AS bucket, COUNT(*)
		  FROM forward_message_mappings f JOIN report_scope p ON p.id=f.community_id
		 WHERE f.tenant_id=? AND f.target_applied_at>=? AND f.target_applied_at<? AND f.target_message_id>0
		 GROUP BY f.community_id, bucket
		UNION ALL
		SELECT 3, g.community_id, g.occurred_at DIV 86400 AS bucket, COUNT(*)
		  FROM managed_guard_audit g JOIN report_scope p ON p.id=g.community_id
		 WHERE g.tenant_id=? AND g.occurred_at>=? AND g.occurred_at<? AND g.event='case.deleted'
		 GROUP BY g.community_id, bucket`, slots)
	const summaryCounts = `
		UNION ALL
		SELECT 1, s.community_id, DATEDIFF(s.created_at, '1970-01-01') AS bucket, COUNT(*)
		  FROM summaries s JOIN report_scope p ON p.id=s.community_id
		 WHERE s.tenant_id=? AND s.created_at>=? AND s.created_at<?
		 GROUP BY s.community_id, bucket`
	rows, err := r.scoped.QueryContext(ctx, managedCounts+summaryCounts, append(args, tid, since, end)...)
	const mysqlNoSuchTable = 1146
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == mysqlNoSuchTable {
		// Hosted installs can omit legacy summaries. Every required table is
		// queried again, so a missing managed table still returns an error.
		rows, err = r.scoped.QueryContext(ctx, managedCounts, args...)
	}
	if err != nil {
		return ActivityReport{}, err
	}
	defer rows.Close()
	firstDay := since.Unix() / 86400
	for rows.Next() {
		var (
			kind          activityKind
			community     string
			bucket, count int64
		)
		if err := rows.Scan(&kind, &community, &bucket, &count); err != nil {
			return ActivityReport{}, err
		}
		pos, found := communityPositions[community]
		day := bucket - firstDay
		if !found || day < 0 || day >= int64(days) {
			return ActivityReport{}, fmt.Errorf("activity result outside the authorized scope or interval")
		}
		out.Total.add(kind, count)
		out.Daily[day].ActivityCounts.add(kind, count)
		out.ByCommunity[pos].ActivityCounts.add(kind, count)
	}
	return out, rows.Err()
}
