package knowledgearchive

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"unicode"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var ErrChannelAIDisabled = errors.New("channel AI is disabled or the archive changed")
var ErrNoSources = errors.New("no current archive sources for this request")
var ErrChannelAIConflict = errors.New("channel AI settings changed")

type ChannelAISettings struct {
	Version      string `json:"version"`
	Summary      bool   `json:"summary_enabled"`
	Assistant    bool   `json:"assistant_enabled"`
	Model        string `json:"model"`
	CredentialID string `json:"credential_id,omitempty"`
	Archived     bool   `json:"archive_enabled"`
}

func readChannelAI(ctx context.Context, db rowQueryer, c tenant.ManagedChat) (ChannelAISettings, error) {
	var p ChannelAISettings
	row, err := db.QueryRowContext(ctx, `SELECT COALESCE(s.version,''),COALESCE(s.summary_enabled,FALSE),COALESCE(s.assistant_enabled,FALSE),
		COALESCE(s.model,''),COALESCE(s.credential_id,''),COALESCE(a.enabled,FALSE)
		FROM managed_chats c LEFT JOIN private_channel_ai_settings s ON s.tenant_id=c.tenant_id AND s.community_id=c.community_id AND s.managed_chat_id=c.id
		LEFT JOIN private_knowledge_archives a ON a.tenant_id=c.tenant_id AND a.community_id=c.community_id AND a.managed_chat_id=c.id
		WHERE c.tenant_id=? AND c.community_id=? AND c.id=? AND c.telegram_chat_id=? AND c.enabled=TRUE AND c.chat_type='channel'`, c.TenantID, c.CommunityID, c.ID, c.TelegramChatID)
	if err != nil {
		return p, err
	}
	err = row.Scan(&p.Version, &p.Summary, &p.Assistant, &p.Model, &p.CredentialID, &p.Archived)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrArchiveChatUnavailable
	}
	return p, err
}

func (s *Store) ChannelAI(ctx context.Context, c tenant.ManagedChat) (ChannelAISettings, error) {
	if err := validateChat(ctx, c); err != nil {
		return ChannelAISettings{}, err
	}
	return readChannelAI(ctx, s.db, c)
}

func (s *Store) SetChannelAI(ctx context.Context, c tenant.ManagedChat, p ChannelAISettings) (ChannelAISettings, error) {
	if err := validateChat(ctx, c); err != nil {
		return ChannelAISettings{}, err
	}
	if len(p.Model) > 128 || len(p.CredentialID) > 32 || (p.Summary || p.Assistant) && strings.TrimSpace(p.Model) == "" {
		return ChannelAISettings{}, ErrInvalidMutation
	}
	err := s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lockChat(ctx, tx, c); err != nil {
			return err
		}
		old, err := readChannelAI(ctx, tx, c)
		if err != nil {
			return err
		}
		if old.Version != p.Version {
			return ErrChannelAIConflict
		}
		if (p.Summary || p.Assistant) && !old.Archived {
			return ErrChannelAIDisabled
		}
		p.Archived = old.Archived
		if p == old {
			return nil
		}
		p.Version = database.NewUUIDv7Hex()
		if old.Version == "" {
			_, err = tx.ExecContext(ctx, `INSERT INTO private_channel_ai_settings (tenant_id,community_id,managed_chat_id,version,summary_enabled,assistant_enabled,model,credential_id)
				VALUES (?,?,?,?,?,?,?,?)`, c.TenantID, c.CommunityID, c.ID, p.Version, p.Summary, p.Assistant, p.Model, p.CredentialID)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE private_channel_ai_settings SET version=?,summary_enabled=?,assistant_enabled=?,model=?,credential_id=?
				WHERE tenant_id=? AND community_id=? AND managed_chat_id=?`, p.Version, p.Summary, p.Assistant, p.Model, p.CredentialID, c.TenantID, c.CommunityID, c.ID)
		}
		return err
	})
	return p, err
}

type groupEvidence struct{}

func ForTelegram(ctx context.Context) context.Context {
	return context.WithValue(ctx, groupEvidence{}, true)
}
func (s *Store) BlockTelegramEvidence(ctx context.Context, chat tenant.ManagedChat, id int64) error {
	if err := validateChat(ctx, chat); err != nil {
		return err
	}
	const removePermission = `DELETE FROM assistant_source_permissions WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND telegram_message_id=?`
	if s.dialect != database.DialectMySQL {
		_, err := s.db.ExecContext(ctx, removePermission, chat.TenantID, chat.CommunityID, chat.ID, id)
		return err
	}
	return s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lockChat(ctx, tx, chat); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, removePermission, chat.TenantID, chat.CommunityID, chat.ID, id); err != nil {
			return err
		}
		return s.blockVerifiedIndexHistory(ctx, tx, chat, id)
	})
}

// ChannelSources rehydrates current revisions under live authorization while
// preserving the rank returned by the private index or local text search.
func (s *Store) ChannelSources(ctx context.Context, c tenant.ManagedChat, version string, question bool, limit int, candidates []Source) ([]Source, error) {
	if err := validateChat(ctx, c); err != nil {
		return nil, err
	}
	if version == "" || limit < 1 || limit > MaxPageSize || len(candidates) > MaxPageSize {
		return nil, ErrInvalidMutation
	}
	if candidates != nil && len(candidates) == 0 {
		return nil, ErrNoSources
	}
	args := []any{c.TenantID, c.CommunityID, c.ID, c.TelegramChatID, version}
	query := `SELECT s.telegram_message_id,s.revision,s.published_at,s.content FROM private_knowledge_sources s
		JOIN managed_chats c ON c.tenant_id=s.tenant_id AND c.community_id=s.community_id AND c.id=s.managed_chat_id
		JOIN private_knowledge_archives a ON a.tenant_id=c.tenant_id AND a.community_id=c.community_id AND a.managed_chat_id=c.id
		JOIN private_channel_ai_settings p ON p.tenant_id=c.tenant_id AND p.community_id=c.community_id AND p.managed_chat_id=c.id
		WHERE s.tenant_id=? AND s.community_id=? AND s.managed_chat_id=? AND c.telegram_chat_id=? AND p.version=?
		  AND c.enabled=TRUE AND c.chat_type='channel' AND a.enabled=TRUE AND s.deleted=FALSE AND s.content<>''`
	if question {
		query += " AND p.assistant_enabled=TRUE"
	} else {
		query += " AND p.summary_enabled=TRUE"
	}
	if restricted, _ := ctx.Value(groupEvidence{}).(bool); restricted {
		query += ` AND EXISTS(SELECT 1 FROM assistant_source_permissions allow_group WHERE allow_group.tenant_id=s.tenant_id AND allow_group.community_id=s.community_id AND allow_group.managed_chat_id=s.managed_chat_id AND allow_group.telegram_message_id=s.telegram_message_id AND allow_group.revision=s.revision)`
	}
	if len(candidates) > 0 {
		query += " AND s.telegram_message_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(candidates)), ",") + ")"
		for _, v := range candidates {
			args = append(args, v.MessageID)
		}
	}
	query += " ORDER BY s.telegram_message_id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Source
	for rows.Next() {
		var v Source
		if err := rows.Scan(&v.MessageID, &v.Revision, &v.PublishedAt, &v.Text); err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(candidates) > 0 {
		fresh := make(map[int64]Source, len(result))
		for _, v := range result {
			fresh[v.MessageID] = v
		}
		result = nil
		for _, cand := range candidates {
			if v, ok := fresh[cand.MessageID]; ok && v.Revision == cand.Revision {
				result = append(result, v)
			}
		}
	}
	if len(result) == 0 {
		return nil, ErrNoSources
	}
	return result, nil
}

// RankRecentSources is the no-embedding fallback. Latin words and adjacent Han
// characters are matched in the latest bounded source window, with recency as a tie-breaker.
func RankRecentSources(question string, sources []Source, limit int) []Source {
	type match struct {
		source Source
		score  int
	}
	terms := make(map[string]bool)
	var latin []rune
	var previous rune
	flush := func() {
		if len(latin) > 0 {
			terms[string(latin)] = true
			latin = nil
		}
	}
	for _, r := range strings.ToLower(question) {
		if len(terms) >= 32 {
			break
		}
		if unicode.Is(unicode.Han, r) {
			flush()
			if previous != 0 {
				terms[string([]rune{previous, r})] = true
			}
			previous = r
		} else {
			if previous != 0 && len(terms) == 0 {
				terms[string(previous)] = true
			}
			previous = 0
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				latin = append(latin, r)
			} else {
				flush()
			}
		}
	}
	flush()
	if len(terms) == 0 && previous != 0 {
		terms[string(previous)] = true
	}
	var hits []match
	for _, v := range sources {
		body := strings.ToLower(v.Text)
		n := 0
		for term := range terms {
			if strings.Contains(body, term) {
				n++
			}
		}
		if n > 0 {
			hits = append(hits, match{v, n})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	n := max(0, min(limit, len(hits)))
	out := make([]Source, 0, n)
	for _, v := range hits[:n] {
		out = append(out, v.source)
	}
	return out
}
