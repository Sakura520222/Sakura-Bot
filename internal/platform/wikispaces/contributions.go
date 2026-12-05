// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package wikispaces

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const MaxPublicContributionItems = 20

const (
	maxContributionProbes = 8
	contributionProofTime = 4 * time.Second
)

type PublicContribution struct {
	Title       string `json:"title"`
	SpaceName   string `json:"space_name"`
	URL         string `json:"url"`
	PublishedAt int64  `json:"published_at"`
}

type PublicContributionList struct {
	Items   []PublicContribution `json:"items"`
	Partial bool                 `json:"partial"`
}

type contributionCandidate struct {
	tenantID, communityID, spaceID, publicationID, revisionID string
}

type provenContribution struct {
	candidate contributionCandidate
	assets    []tenant.ManagedChat
	revisions []int64
}

const contributionFrom = ` FROM wiki_spaces w
 JOIN tenants t ON t.id=w.tenant_id AND t.status='active'
 JOIN wiki_space_publications pub ON pub.tenant_id=w.tenant_id AND pub.community_id=w.community_id AND pub.space_id=w.id AND pub.id=w.public_current
 JOIN wiki_space_manifest m ON m.tenant_id=pub.tenant_id AND m.community_id=pub.community_id AND m.space_id=pub.space_id AND m.publication_id=pub.id
 JOIN wiki_space_revisions r ON r.tenant_id=m.tenant_id AND r.community_id=m.community_id AND r.space_id=m.space_id AND r.id=m.revision_id AND r.slug=m.slug AND r.state='approved'
 WHERE w.enabled=TRUE AND w.deleted=FALSE AND `

// The channel-owner's public consent covers evidence from the current enrollment.
// eligible(true) independently enforces Wiki grants and live evidence revisions.
const contributionEnrolled = ` AND NOT EXISTS (
 SELECT 1 FROM wiki_space_evidence ev
 WHERE ev.tenant_id=r.tenant_id AND ev.community_id=r.community_id AND ev.space_id=r.space_id AND ev.revision_id=r.id
 AND NOT EXISTS (
  SELECT 1 FROM channel_index_enrollments i
  JOIN private_knowledge_sources ks ON ks.tenant_id=i.tenant_id AND ks.community_id=i.community_id AND ks.managed_chat_id=i.managed_chat_id
   AND ks.telegram_message_id=ev.message_id AND ks.revision=ev.source_revision
  WHERE i.tenant_id=ev.tenant_id AND i.community_id=ev.community_id AND i.managed_chat_id=ev.asset_id AND i.main_bot_id=?
  AND i.enabled=TRUE AND i.public_consent=TRUE AND i.public_username<>'' AND i.public_since>0
  AND ks.published_at*1000>=i.started_at
 ))`

// PublicContributions looks up approved publications, confirms each evidence
// channel's consent, and only then reads the card inside its tenant.
func (s *Store) PublicContributions(ctx context.Context, index *channelindex.Store, mainBotID int64, verify channelindex.Verifier, limit int) (PublicContributionList, error) {
	read, err := s.preparePublicContributions(ctx, index, mainBotID, verify, "", limit)
	if err != nil {
		return PublicContributionList{Items: []PublicContribution{}}, err
	}
	return read(ctx)
}

func (s *Store) SearchPublicContributions(ctx context.Context, index *channelindex.Store, mainBotID int64, verify channelindex.Verifier, query string, limit int) (PublicContributionList, error) {
	read, err := s.PreparePublicContributionSearch(ctx, index, mainBotID, verify, query, limit)
	if err != nil {
		return PublicContributionList{}, err
	}
	return read(ctx)
}

// PreparePublicContributionSearch verifies the candidate channels with
// Telegram. Its request-local reader fetches titles only after checking the
// current manifest, source revisions and the exact public grants again.
func (s *Store) PreparePublicContributionSearch(ctx context.Context, index *channelindex.Store, mainBotID int64, verify channelindex.Verifier, query string, limit int) (func(context.Context) (PublicContributionList, error), error) {
	query = strings.TrimSpace(query)
	if !validText(query, 512) {
		return nil, ErrInput
	}
	return s.preparePublicContributions(ctx, index, mainBotID, verify, query, limit)
}

func (s *Store) preparePublicContributions(ctx context.Context, index *channelindex.Store, mainBotID int64, verify channelindex.Verifier, query string, limit int) (func(context.Context) (PublicContributionList, error), error) {
	partial := false
	if index == nil || mainBotID <= 0 || verify == nil || limit < 1 || limit > MaxPublicContributionItems {
		return nil, ErrInput
	}
	candidateLimit := limit * 4
	candidates, err := s.publicContributionCandidates(ctx, mainBotID, query, candidateLimit+1)
	if err != nil {
		return nil, err
	}
	proofCtx, cancel := context.WithTimeout(ctx, contributionProofTime)
	defer cancel()
	type proof struct {
		revision int64
		partial  bool
	}
	proofs := make(map[tenant.ManagedChat]proof)
	proven := make([]provenContribution, 0, limit)
	for _, candidate := range candidates[:min(candidateLimit, len(candidates))] {
		if proofCtx.Err() != nil {
			partial = true
			break
		}
		scope := tenant.Context{TenantID: candidate.tenantID, CommunityID: candidate.communityID}
		scoped := tenant.WithContext(ctx, scope)
		assets, err := s.contributionAssets(scoped, candidate)
		if err != nil {
			return nil, err
		}
		revisions := make([]int64, 0, len(assets))
		for _, asset := range assets {
			p, known := proofs[asset]
			if !known {
				if len(proofs) >= maxContributionProbes || proofCtx.Err() != nil {
					partial = true
					break
				}
				consent, err := index.Admit(tenant.WithContext(proofCtx, scope), asset, mainBotID, true, verify)
				switch {
				case err == nil:
					p.revision = consent.Revision
				case errors.Is(err, channelindex.ErrUnavailable), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
					p.partial = true
				case !contributionUnavailable(err):
					return nil, err
				}
				proofs[asset] = p
			}
			partial = partial || p.partial
			if p.revision <= 0 {
				break
			}
			revisions = append(revisions, p.revision)
		}
		if len(assets) == 0 || len(revisions) != len(assets) {
			continue
		}
		proven = append(proven, provenContribution{candidate, assets, revisions})
		if len(proven) == limit {
			break
		}
	}
	// Keep Telegram calls outside the transactions that confirm the final public cards.
	return func(ctx context.Context) (PublicContributionList, error) {
		out := PublicContributionList{Items: []PublicContribution{}, Partial: partial}
		for _, item := range proven {
			candidate := item.candidate
			scoped := tenant.WithContext(ctx, tenant.Context{TenantID: candidate.tenantID, CommunityID: candidate.communityID})
			card, err := s.confirmedContribution(scoped, index, mainBotID, candidate, item.assets, item.revisions)
			if errors.Is(err, sql.ErrNoRows) || contributionUnavailable(err) {
				continue
			}
			if err != nil {
				return out, err
			}
			out.Items = append(out.Items, card)
		}
		out.Partial = out.Partial || len(out.Items) < limit && len(candidates) > candidateLimit
		return out, nil
	}, nil
}

func (s *Store) publicContributionCandidates(ctx context.Context, mainBotID int64, query string, limit int) ([]contributionCandidate, error) {
	sqlQuery := `SELECT w.tenant_id,w.community_id,w.id,pub.id,r.id` + contributionFrom + eligible(true) + contributionEnrolled
	args := []any{mainBotID}
	if query != "" {
		sqlQuery += ` AND (INSTR(LOWER(r.title),LOWER(?))>0 OR INSTR(LOWER(r.markdown),LOWER(?))>0)`
		args = append(args, query, query)
	}
	sqlQuery += ` ORDER BY pub.created_ms DESC,w.slug,m.slug LIMIT ?`
	//nolint:tenantsql // Platform discovery reads only IDs of eligible, opted-in public publications. Cards are read after scoped authorization.
	rows, err := s.db.Raw().QueryContext(ctx, sqlQuery, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []contributionCandidate
	for rows.Next() {
		var c contributionCandidate
		if err := rows.Scan(&c.tenantID, &c.communityID, &c.spaceID, &c.publicationID, &c.revisionID); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}

func (s *Store) contributionAssets(ctx context.Context, c contributionCandidate) ([]tenant.ManagedChat, error) {
	rows, err := s.db.Scoped().QueryContext(ctx, `SELECT DISTINCT ev.asset_id,COALESCE(ch.telegram_chat_id,0) FROM wiki_space_evidence ev
 LEFT JOIN managed_chats ch ON ch.tenant_id=ev.tenant_id AND ch.community_id=ev.community_id AND ch.id=ev.asset_id
 WHERE ev.tenant_id=? AND ev.community_id=? AND ev.space_id=? AND ev.revision_id=? ORDER BY ev.asset_id`, c.tenantID, c.communityID, c.spaceID, c.revisionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var assets []tenant.ManagedChat
	for rows.Next() {
		chat := tenant.ManagedChat{TenantID: c.tenantID, CommunityID: c.communityID, ChatType: tenant.ChatTypeChannel, Enabled: true}
		if err := rows.Scan(&chat.ID, &chat.TelegramChatID); err != nil {
			return nil, err
		}
		if chat.TelegramChatID >= 0 {
			return nil, nil
		}
		assets = append(assets, chat)
	}
	return assets, rows.Err()
}

func (s *Store) confirmedContribution(ctx context.Context, index *channelindex.Store, mainBotID int64, c contributionCandidate, assets []tenant.ManagedChat, revisions []int64) (card PublicContribution, err error) {
	err = s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		for i, asset := range assets {
			if err := index.Gate(ctx, tx, asset, mainBotID, revisions[i], true); err != nil {
				return err
			}
		}
		row, err := tx.QueryRowContext(ctx, `SELECT r.title,w.name,w.slug,m.slug,pub.created_ms`+contributionFrom+eligible(true)+contributionEnrolled+
			` AND w.tenant_id=? AND w.community_id=? AND w.id=? AND pub.id=? AND r.id=?`, mainBotID, c.tenantID, c.communityID, c.spaceID, c.publicationID, c.revisionID)
		if err != nil {
			return err
		}
		var spaceSlug, pageSlug string
		if err := row.Scan(&card.Title, &card.SpaceName, &spaceSlug, &pageSlug, &card.PublishedAt); err != nil {
			return err
		}
		if !validSlug(spaceSlug) || !validSlug(pageSlug) {
			return sql.ErrNoRows
		}
		card.URL = "/w/" + spaceSlug + "/pages/" + pageSlug
		return nil
	})
	return card, err
}

func contributionUnavailable(err error) bool {
	return errors.Is(err, channelindex.ErrInactive) || errors.Is(err, channelindex.ErrConflict) ||
		errors.Is(err, channelindex.ErrForbidden) || errors.Is(err, channelindex.ErrTelegram)
}
