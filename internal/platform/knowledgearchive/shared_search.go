package knowledgearchive

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const MaxSelectedShares = 8

var shareID = regexp.MustCompile(`^[a-f0-9]{32}$`)

func ValidShareID(s string) bool { return shareID.MatchString(s) }

type SharedEvidence struct {
	ShareID     string `json:"source_id"`
	Label       string `json:"source_name"`
	MessageID   int64  `json:"message_id"`
	Revision    int64  `json:"revision"`
	PublishedAt int64  `json:"published_at"`
	Text        string `json:"text,omitempty"`
	score       float64
}
type visibleGrant struct {
	chat      tenant.ManagedChat
	label, id string
}

func (s *Sharing) visible(ctx context.Context, id string) (visibleGrant, error) {
	var g visibleGrant
	if _, err := tenant.RequireTenantID(ctx); err != nil {
		return g, err
	}
	if !ValidShareID(id) {
		return g, ErrInvalidMutation
	}
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT g.id,g.public_name,g.tenant_id,g.community_id,g.managed_chat_id`+liveGrantJoin+` AND g.id=? AND j.model_id=? AND j.dimension=?`, id, s.model.ID, s.model.Dimension).
		Scan(&g.id, &g.label, &g.chat.TenantID, &g.chat.CommunityID, &g.chat.ID)
	g.chat.Enabled = true
	g.chat.ChatType = tenant.ChatTypeChannel
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrSharedDenied
	}
	return g, err
}

// Sharing requires the same revision-specific Telegram protection proof used
// for assistant replies. Unverified legacy revisions remain private.
const trustedSharedRevision = ` AND EXISTS(SELECT 1 FROM assistant_source_permissions p
	WHERE p.tenant_id=s.tenant_id AND p.community_id=s.community_id AND p.managed_chat_id=s.managed_chat_id
	  AND p.telegram_message_id=s.telegram_message_id AND p.revision=s.revision)
	AND NOT EXISTS(SELECT 1 FROM edge_source_origins eo WHERE eo.tenant_id=s.tenant_id AND eo.community_id=s.community_id
	  AND eo.managed_chat_id=s.managed_chat_id AND eo.telegram_message_id=s.telegram_message_id AND eo.revision=s.revision) `

func (s *Sharing) evidence(ctx context.Context, g visibleGrant, message, revision int64) (SharedEvidence, error) {
	origin := tenant.WithContext(ctx, tenant.Context{TenantID: g.chat.TenantID})
	row, err := s.archive.db.QueryRowContext(origin, `SELECT s.published_at,s.content FROM private_knowledge_sources s
		JOIN shared_knowledge_refs f ON f.tenant_id=s.tenant_id AND f.message_id=s.telegram_message_id AND f.revision=s.revision
		WHERE s.tenant_id=? AND s.community_id=? AND s.managed_chat_id=? AND f.grant_id=? AND s.telegram_message_id=? AND s.revision=?
		  AND s.deleted=FALSE AND s.content<>'' `+trustedSharedRevision+` AND EXISTS(SELECT 1`+liveGrantJoin+`
		      AND g.id=f.grant_id AND g.tenant_id=s.tenant_id AND g.community_id=s.community_id AND g.managed_chat_id=s.managed_chat_id
		      AND j.model_id=? AND j.dimension=?)`, g.chat.TenantID, g.chat.CommunityID, g.chat.ID, g.id, message, revision, s.model.ID, s.model.Dimension)
	if err != nil {
		return SharedEvidence{}, err
	}
	h := SharedEvidence{ShareID: g.id, Label: g.label, MessageID: message, Revision: revision}
	if err = row.Scan(&h.PublishedAt, &h.Text); errors.Is(err, sql.ErrNoRows) {
		return h, ErrSharedDenied
	} else if err != nil {
		return h, err
	}
	h.Text = SharedText(h.Text)
	if h.Text == "" {
		return h, ErrSharedDenied
	}
	return h, nil
}

func (s *Sharing) Citation(ctx context.Context, id string, message, revision int64) (SharedEvidence, error) {
	if !s.Ready() {
		return SharedEvidence{}, ErrSharedUnavailable
	}
	if message < 1 || revision < 1 {
		return SharedEvidence{}, ErrInvalidMutation
	}
	g, err := s.visible(ctx, id)
	if err != nil {
		return SharedEvidence{}, err
	}
	return s.evidence(ctx, g, message, revision)
}

func (s *Sharing) Search(ctx context.Context, ids []string, query string, limit int) ([]SharedEvidence, error) {
	if !s.Ready() {
		return nil, ErrSharedUnavailable
	}
	if len(ids) < 1 || len(ids) > MaxSelectedShares || strings.TrimSpace(query) == "" || len(query) > 4096 || limit < 1 || limit > 8 {
		return nil, ErrInvalidMutation
	}
	seen := make(map[string]bool, len(ids))
	// Resolve the complete allowlist before the paid query embedding or any vector read.
	for _, id := range ids {
		if seen[id] {
			return nil, ErrInvalidMutation
		}
		seen[id] = true
		if _, err := s.visible(ctx, id); err != nil {
			return nil, err
		}
	}
	err := s.archive.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		return s.reserveDaily(ctx, tx, "shared_questions", int64(len(query)), int64(s.limits.DailyQuestions)*4096, s.limits.DailyQuestions)
	})
	if err != nil {
		return nil, err
	}
	vec, err := s.embed(ctx, query)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		grant             visibleGrant
		message, revision int64
		score             float64
	}
	var candidates []candidate
	for _, id := range ids {
		g, err := s.visible(ctx, id)
		if err != nil {
			return nil, err
		}
		origin := tenant.WithContext(ctx, tenant.Context{TenantID: g.chat.TenantID})
		scope, err := vectorstore.NewSharedScope(origin, &g.chat, s.model, g.id)
		if err != nil {
			return nil, err
		}
		vectors, err := s.vectors.Search(origin, scope, vec, limit)
		if err != nil {
			return nil, err
		}
		for _, v := range vectors {
			message, err := strconv.ParseInt(v.ID, 10, 64)
			if err != nil || message < 1 {
				continue
			}
			revision, err := strconv.ParseInt(v.Text, 10, 64)
			if err != nil || revision < 1 {
				continue
			}
			candidates = append(candidates, candidate{g, message, revision, v.Score})
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].score > candidates[j].score })
	result := make([]SharedEvidence, 0, limit)
	for _, v := range candidates {
		hit, err := s.evidence(ctx, v.grant, v.message, v.revision)
		if errors.Is(err, ErrSharedDenied) {
			continue
		}
		if err != nil {
			return nil, err
		}
		hit.score = v.score
		result = append(result, hit)
		if len(result) == limit {
			break
		}
	}
	if len(result) == 0 {
		return nil, ErrNoSources
	}
	return result, nil
}

func (s *Sharing) Verify(ctx context.Context, evidence []SharedEvidence) error {
	if _, err := tenant.RequireTenantID(ctx); err != nil {
		return err
	}
	if !s.Ready() || len(evidence) == 0 || len(evidence) > 8 {
		return ErrSharedDenied
	}
	var clauses []string
	args := []any{s.model.ID, s.model.Dimension}
	for _, h := range evidence {
		clauses = append(clauses, "(f.grant_id=? AND f.message_id=? AND f.revision=?)")
		args = append(args, h.ShareID, h.MessageID, h.Revision)
	}
	// One database snapshot for the entire prompt. In particular, source A cannot
	// disappear between independent validation snapshots for A and source B.
	var count int
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT COUNT(*) FROM shared_knowledge_refs f
		WHERE f.tenant_id=(SELECT g.tenant_id`+liveGrantJoin+` AND g.id=f.grant_id AND j.model_id=? AND j.dimension=?
		  AND EXISTS(SELECT 1 FROM private_knowledge_sources s WHERE s.tenant_id=g.tenant_id AND s.community_id=g.community_id
		    AND s.managed_chat_id=g.managed_chat_id AND s.telegram_message_id=f.message_id AND s.revision=f.revision AND s.deleted=FALSE AND s.content<>'' `+trustedSharedRevision+`))
		AND (`+strings.Join(clauses, " OR ")+")", args...).Scan(&count)
	if err == nil && count != len(evidence) {
		return ErrSharedDenied
	}
	return err
}
