// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/channelsearch"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

const publicChannelSearchPath = "/api/public/channel-index/search"

var (
	publicChannelSearchSlots = make(chan struct{}, 4)
	errPublicChannelBusy     = errors.New("public channel search busy")
	errPublicChannelDown     = errors.New("public channel search unavailable")
)

type PublicChannelPost struct {
	Title       string `json:"title"`
	Excerpt     string `json:"excerpt"`
	URL         string `json:"url"`
	PublishedAt int64  `json:"published_at"`
}

type PublicChannelSearchResult struct {
	Items   []PublicChannelPost `json:"items"`
	Partial bool                `json:"partial"`
}

type publicChannelScopeCache struct {
	mu         sync.Mutex
	botID      int64
	validUntil time.Time
	scopes     []channelsearch.Scope
	chats      map[channelsearch.Scope]tenant.ManagedChat
}

func (s *Server) publicChannelSearch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	query := wikiQuery{request: r}
	text := strings.TrimSpace(query.text("q", "", 120))
	limit := query.number("limit", 10, 1, 20)
	if !query.valid(w) {
		return
	}
	result, err := s.SearchPublicChannelPosts(r.Context(), text, limit)
	switch {
	case errors.Is(err, channelsearch.ErrInvalid):
		writeHTTPError(w, http.StatusBadRequest, "请输入搜索关键词")
	case errors.Is(err, errPublicChannelBusy):
		writeHTTPError(w, http.StatusTooManyRequests, "频道搜索繁忙，请稍后重试")
	case err != nil:
		writeHTTPError(w, http.StatusServiceUnavailable, "频道搜索暂时不可用")
	default:
		writeJSON(w, http.StatusOK, result)
	}
}

func (s *Server) SearchPublicChannelPosts(ctx context.Context, text string, limit int) (PublicChannelSearchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	read, err := s.preparePublicChannelPosts(ctx, text, limit)
	if err != nil {
		return PublicChannelSearchResult{Items: []PublicChannelPost{}}, err
	}
	return read(ctx), nil
}

// Preparation keeps only source references and the Telegram consent versions.
// The combined search reads the actual excerpts after its other remote calls.
func (s *Server) preparePublicChannelPosts(ctx context.Context, text string, limit int) (func(context.Context) PublicChannelSearchResult, error) {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 1024 || limit < 1 || limit > 20 {
		return nil, channelsearch.ErrInvalid
	}
	idx, err := OpenChannelSearch(s.deps.Config)
	botID, hasBot := tg.BotIDFromToken(s.botToken())
	if err != nil || idx == nil || !hasBot || s.deps.DB == nil || s.deps.ChannelIndex == nil {
		return nil, errPublicChannelDown
	}
	select {
	case publicChannelSearchSlots <- struct{}{}:
		defer func() { <-publicChannelSearchSlots }()
	default:
		return nil, errPublicChannelBusy
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	scopes, chats, err := s.publicSearchScopes.get(ctx, s.deps.DB.PlatformDB(), botID)
	if err != nil {
		return nil, errPublicChannelDown
	}
	refs, err := idx.SearchPublished(ctx, scopes, text, limit*2)
	if err != nil {
		return nil, errPublicChannelDown
	}
	partial := false
	verified := make(map[channelsearch.Scope]channelindex.Enrollment)
	for _, ref := range refs {
		if _, seen := verified[ref.Scope]; seen {
			continue
		}
		if len(verified) >= 8 || ctx.Err() != nil {
			partial = true
			break
		}
		chat := chats[ref.Scope]
		scoped := tenant.WithContext(ctx, tenant.Context{TenantID: chat.TenantID, CommunityID: chat.CommunityID})
		grant, err := s.deps.ChannelIndex.Admit(scoped, chat, botID, true, s.verifyIndexMain)
		if err != nil && !errors.Is(err, channelindex.ErrInactive) && !errors.Is(err, channelindex.ErrTelegram) && !errors.Is(err, channelindex.ErrConflict) {
			partial = true
		}
		verified[ref.Scope] = grant
	}
	return func(ctx context.Context) PublicChannelSearchResult {
		result := PublicChannelSearchResult{Items: make([]PublicChannelPost, 0), Partial: partial}
		for _, ref := range refs {
			if len(result.Items) >= limit || ctx.Err() != nil {
				result.Partial = result.Partial || ctx.Err() != nil
				break
			}
			grant := verified[ref.Scope]
			if grant.StartedAt != ref.Generation || grant.PublicUsername == "" {
				continue
			}
			chat := chats[ref.Scope]
			scoped := tenant.WithContext(ctx, tenant.Context{TenantID: chat.TenantID, CommunityID: chat.CommunityID})
			post, err := s.readPublicChannelPost(scoped, botID, ref, chat, grant)
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, channelindex.ErrInactive) || errors.Is(err, channelindex.ErrConflict) {
				continue
			}
			if err != nil {
				result.Partial = true
				continue
			}
			result.Items = append(result.Items, post)
		}
		return result
	}, nil
}

// This cache only supplies candidate scopes. Every returned item still passes
// live Telegram proof and the final scoped consent/revision transaction.
func (c *publicChannelScopeCache) get(ctx context.Context, db *database.PlatformDB, botID int64) ([]channelsearch.Scope, map[channelsearch.Scope]tenant.ManagedChat, error) {
	c.mu.Lock()
	if c.botID == botID && time.Now().Before(c.validUntil) {
		scopes, chats := c.scopes, c.chats
		c.mu.Unlock()
		return scopes, chats, nil
	}
	c.mu.Unlock()
	scopes, chats, err := publishedChannelScopes(ctx, db, botID)
	if err != nil {
		return nil, nil, err
	}
	c.mu.Lock()
	c.botID, c.scopes, c.chats = botID, scopes, chats
	c.validUntil = time.Now().Add(5 * time.Second)
	c.mu.Unlock()
	return scopes, chats, nil
}

func publishedChannelScopes(ctx context.Context, db *database.PlatformDB, botID int64) ([]channelsearch.Scope, map[channelsearch.Scope]tenant.ManagedChat, error) {
	rows, err := db.Raw().QueryContext(ctx, `SELECT e.tenant_id,e.community_id,e.managed_chat_id,e.started_at,e.telegram_chat_id
		FROM channel_index_enrollments e JOIN managed_chats c ON c.tenant_id=e.tenant_id AND c.community_id=e.community_id AND c.id=e.managed_chat_id
		JOIN tenants t ON t.id=e.tenant_id AND t.status='active'
		WHERE e.main_bot_id=? AND e.enabled=TRUE AND e.public_consent=TRUE AND e.public_since>0 AND e.public_username<>''
		AND c.enabled=TRUE AND c.chat_type='channel' AND c.telegram_chat_id=e.telegram_chat_id LIMIT ?`, botID, channelsearch.MaxPublishedScopes+1)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	scopes := make([]channelsearch.Scope, 0)
	chats := make(map[channelsearch.Scope]tenant.ManagedChat)
	for rows.Next() {
		if len(scopes) >= channelsearch.MaxPublishedScopes {
			return nil, nil, channelsearch.ErrInvalid
		}
		var scope channelsearch.Scope
		var peer int64
		if err := rows.Scan(&scope.TenantID, &scope.CommunityID, &scope.AssetID, &scope.Generation, &peer); err != nil {
			return nil, nil, err
		}
		scopes = append(scopes, scope)
		chats[scope] = tenant.ManagedChat{TenantID: scope.TenantID, CommunityID: scope.CommunityID, ID: scope.AssetID, TelegramChatID: peer, ChatType: tenant.ChatTypeChannel, Enabled: true}
	}
	return scopes, chats, rows.Err()
}

func (s *Server) readPublicChannelPost(ctx context.Context, botID int64, ref channelsearch.Reference, chat tenant.ManagedChat, grant channelindex.Enrollment) (post PublicChannelPost, err error) {
	err = s.deps.DB.ScopedDB().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.deps.ChannelIndex.Gate(ctx, tx, chat, botID, grant.Revision, true); err != nil {
			return err
		}
		row, err := tx.QueryRowContext(ctx, `SELECT c.title,s.content,s.published_at FROM private_knowledge_sources s
			JOIN managed_chats c ON c.tenant_id=s.tenant_id AND c.community_id=s.community_id AND c.id=s.managed_chat_id
			JOIN assistant_source_permissions a ON a.tenant_id=s.tenant_id AND a.community_id=s.community_id AND a.managed_chat_id=s.managed_chat_id
			AND a.telegram_message_id=s.telegram_message_id AND a.revision=s.revision
			WHERE s.tenant_id=? AND s.community_id=? AND s.managed_chat_id=? AND s.telegram_message_id=? AND s.revision=?
			AND s.deleted=FALSE AND s.published_at>=? AND c.enabled=TRUE`,
			ref.TenantID, ref.CommunityID, ref.AssetID, ref.MessageID, ref.Revision, (grant.StartedAt+999)/1000)
		if err != nil {
			return err
		}
		return row.Scan(&post.Title, &post.Excerpt, &post.PublishedAt)
	})
	if err != nil {
		return PublicChannelPost{}, err
	}
	post.Excerpt = strings.TrimSpace(post.Excerpt)
	runes := []rune(post.Excerpt)
	if len(runes) > 320 {
		post.Excerpt = string(runes[:320]) + "…"
	}
	post.URL = "https://t.me/" + grant.PublicUsername + "/" + strconv.FormatInt(ref.MessageID, 10)
	return post, nil
}
