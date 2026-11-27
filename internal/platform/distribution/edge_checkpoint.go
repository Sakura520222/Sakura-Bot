// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// EdgeSourceCheckpoint is saved by the service in the authenticated device
// slot. Agents receive only the source and cursor needed to read Telegram.
type EdgeSourceCheckpoint struct {
	Community, Rule, Lease            string
	Revision, Bot, PTS, Claimed, Wake int64
	Backfill                          BackfillCursor
}

func (w ReconciliationWork) EdgeCheckpoint() EdgeSourceCheckpoint {
	return EdgeSourceCheckpoint{Community: w.Rule.Community, Rule: w.Rule.ID, Revision: w.Rule.Revision,
		Lease: w.lease, Bot: w.BotID, PTS: w.PTS, Claimed: w.claimedAt, Wake: w.wakeRevision, Backfill: w.Backfill}
}

func (s *Store) ResumeEdgeSource(ctx context.Context, device string, c EdgeSourceCheckpoint) (ReconciliationWork, error) {
	r, err := s.edgeRule(ctx, device, c.Community, c.Rule, c.Revision)
	if err != nil {
		return ReconciliationWork{}, err
	}
	row, err := s.scoped.QueryRowContext(ctx, `SELECT pts FROM forward_reconciliation
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND side='source' AND bot_id=?
 AND lease_id=? AND lease_until>?`, r.Tenant, r.Community, r.ID, c.Bot, c.Lease, s.now().UnixMilli())
	if err != nil {
		return ReconciliationWork{}, err
	}
	var pts int64
	if err = row.Scan(&pts); errors.Is(err, sql.ErrNoRows) || err == nil && pts != c.PTS {
		return ReconciliationWork{}, ErrConflict
	}
	if err != nil {
		return ReconciliationWork{}, err
	}
	return ReconciliationWork{Rule: r, BotID: c.Bot, PTS: c.PTS, Side: ReconcileSource, Backfill: c.Backfill,
		lease: c.Lease, claimedAt: c.Claimed, wakeRevision: c.Wake}, nil
}

type EdgeMediaCheckpoint struct {
	Community, Rule, Mapping, Kind, Unique string
	Revision, Source, Bot                  int64
	Attempts                               int
}

func (w ExternalMediaWork) EdgeCheckpoint() EdgeMediaCheckpoint {
	return EdgeMediaCheckpoint{Community: w.Rule.Community, Rule: w.Rule.ID, Revision: w.Rule.Revision,
		Mapping: w.Mapping.ID, Source: w.Mapping.SourceID, Bot: w.Mapping.Bot, Attempts: w.Mapping.Attempts,
		Kind: w.Mapping.Desired.Kind, Unique: w.Mapping.Desired.Media.Unique}
}

func (s *Store) ResumeEdgeMedia(ctx context.Context, device string, c EdgeMediaCheckpoint) (ExternalMediaWork, error) {
	r, err := s.edgeRule(ctx, device, c.Community, c.Rule, c.Revision)
	if err != nil {
		return ExternalMediaWork{}, err
	}
	row, err := s.scoped.QueryRowContext(ctx, "SELECT "+mapFields+` FROM forward_message_mappings
 WHERE tenant_id=? AND community_id=? AND rule_id=? AND id=? AND bot_id=?`, r.Tenant, r.Community, r.ID, c.Mapping, c.Bot)
	if err != nil {
		return ExternalMediaWork{}, err
	}
	m, err := scanMap(row)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!pendingExternalMedia(m, s.now().UnixMilli()) ||
		m.SourceID != c.Source || m.Desired.Kind != c.Kind || m.Desired.Media.Unique != c.Unique) {
		return ExternalMediaWork{}, ErrConflict
	}
	if err != nil {
		return ExternalMediaWork{}, err
	}
	return ExternalMediaWork{Rule: r, Mapping: m}, nil
}

func (s *Store) edgeRule(ctx context.Context, device, community, id string, revision int64) (Rule, error) {
	if _, err := tenant.RequireTenantID(ctx); err != nil {
		return Rule{}, err
	}
	r, err := s.Get(ctx, community, id)
	if err != nil {
		return Rule{}, err
	}
	if device == "" || !r.Enabled || r.External == nil || r.External.Edge != device || r.Revision != revision {
		return Rule{}, ErrConflict
	}
	return r, nil
}
