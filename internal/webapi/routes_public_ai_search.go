// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

const (
	publicAISearchPath      = "/api/v1/ai/public-search"
	publicAISearchKeyPrefix = "public-search:"
	publicAISearchMaxQuery  = 120
)

var errPublicAISearchActorChanged = errors.New("public AI search payer authorization changed")

type publicAISearchRequest struct {
	Query        string `json:"query"`
	Limit        *int   `json:"limit,omitempty"`
	PriceVersion string `json:"price_version,omitempty"`
	CredentialID string `json:"credential_id,omitempty"`
	Model        string `json:"model,omitempty"`
}

type publicAINewsHit struct {
	Title     string `json:"title"`
	Excerpt   string `json:"excerpt"`
	URL       string `json:"url"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

type publicAISearchSource[T any] struct {
	Status string `json:"status"`
	Items  []T    `json:"items"`
}

type publicAISearchPlan struct {
	Query      string                `json:"query"`
	Model      string                `json:"model"`
	Usage      llm.Usage             `json:"usage"`
	Settlement *billing.SettleResult `json:"settlement"`
}

type publicAISearchResponse struct {
	Plan          publicAISearchPlan                                  `json:"plan"`
	ChannelPosts  publicAISearchSource[PublicChannelPost]             `json:"channel_posts"`
	News          publicAISearchSource[publicAINewsHit]               `json:"news"`
	Contributions publicAISearchSource[wikispaces.PublicContribution] `json:"contributions"`
}

type publicAISearchSources struct {
	mainBotID                     int64
	channels, news, contributions bool
}

func (available publicAISearchSources) any() bool {
	return available.channels || available.news || available.contributions
}

func (s *Server) handleV1PublicAISearch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.mayUseTenantAI(w, r) {
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key)+len(publicAISearchKeyPrefix) > 112 || !completionKey.MatchString(key) {
		writeV1Error(w, http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY", "请提供有效的 Idempotency-Key 请求头", nil)
		return
	}
	var req publicAISearchRequest
	if err := readJSONStrict(r, &req, 4096); err != nil {
		s.tenantAIError(w, billing.ErrInferenceInput)
		return
	}
	req.Query = strings.TrimSpace(req.Query)
	limit := 10
	if req.Limit != nil {
		limit = *req.Limit
	}
	if req.Query == "" || utf8.RuneCountInString(req.Query) > 512 || limit < 1 || limit > 20 {
		s.tenantAIError(w, billing.ErrInferenceInput)
		return
	}
	available := s.publicAISources()
	if !available.any() {
		writeV1Error(w, http.StatusServiceUnavailable, "PUBLIC_SEARCH_UNAVAILABLE", "公开搜索暂时不可用", nil)
		return
	}
	scope, _ := tenant.FromContext(r.Context())
	verify := func(ctx context.Context) error {
		if !s.publicAISearchActorCurrent(r.WithContext(ctx), scope) {
			return errPublicAISearchActorChanged
		}
		return nil
	}
	completion, err := s.billingSvc.CompleteWebPublicSearchPlan(r.Context(), s.byokStore, s.platformModel("assistant"), billing.CompletionRequest{
		Prompt: publicAISearchPrompt(req.Query), PriceVersion: req.PriceVersion, CredentialID: req.CredentialID, Model: req.Model,
	}, publicAISearchKeyPrefix+key, verify)
	if errors.Is(err, errPublicAISearchActorChanged) {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", "会话权限已变更", nil)
		return
	}
	if err != nil {
		s.tenantAIError(w, err)
		return
	}
	if !s.publicAISearchActorCurrent(r, scope) {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", "会话权限已变更", nil)
		return
	}
	query, ok := parsePublicAISearchPlan(completion.Content)
	if !ok {
		writeV1Error(w, http.StatusBadGateway, "PUBLIC_SEARCH_PLAN_INVALID", "模型未返回有效搜索词，本次用量已记录", nil)
		return
	}
	result := s.readPublicAISources(r.Context(), available, query, limit)
	result.Plan = publicAISearchPlan{Query: query, Model: completion.Model, Usage: completion.Usage, Settlement: completion.Settlement}
	if !s.publicAISearchActorCurrent(r, scope) {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", "会话权限已变更", nil)
		return
	}
	writeV1OK(w, http.StatusOK, result, "")
}

func (s *Server) publicAISources() publicAISearchSources {
	index, indexErr := OpenChannelSearch(s.deps.Config)
	mainBotID, hasBot := tg.BotIDFromToken(s.botToken())
	verifyChannels := hasBot && s.deps.ChannelIndex != nil && s.deps.DirectBotAPI != nil
	return publicAISearchSources{
		mainBotID:     mainBotID,
		channels:      verifyChannels && indexErr == nil && index != nil && s.deps.DB != nil,
		news:          s.deps.WikiReader != nil && (s.deps.Wiki == nil || s.deps.Wiki.Ready()),
		contributions: verifyChannels && s.deps.WikiSpaces != nil,
	}
}

func (s *Server) readPublicAISources(ctx context.Context, available publicAISearchSources, query string, limit int) publicAISearchResponse {
	result := publicAISearchResponse{
		ChannelPosts:  publicAISearchSource[PublicChannelPost]{Status: "unavailable", Items: []PublicChannelPost{}},
		News:          publicAISearchSource[publicAINewsHit]{Status: "unavailable", Items: []publicAINewsHit{}},
		Contributions: publicAISearchSource[wikispaces.PublicContribution]{Status: "unavailable", Items: []wikispaces.PublicContribution{}},
	}
	var sources sync.WaitGroup
	var readChannels func(context.Context) PublicChannelSearchResult
	var readContributions func(context.Context) (wikispaces.PublicContributionList, error)
	if available.channels {
		sources.Go(func() {
			readChannels, _ = s.preparePublicChannelPosts(ctx, query, limit)
		})
	}
	if available.contributions {
		sources.Go(func() { readContributions = s.prepareAIContributions(ctx, available.mainBotID, query, limit) })
	}
	sources.Wait()
	// All index searches and Telegram checks have finished. Read only the
	// cards and excerpts whose consent and source versions still match now.
	finalCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	if available.news {
		sources.Go(func() { result.News = s.searchAIPublishedNews(finalCtx, query, limit) })
	}
	if readChannels != nil {
		sources.Go(func() {
			posts := readChannels(finalCtx)
			result.ChannelPosts.Status = publicAISourceStatus(posts.Partial)
			result.ChannelPosts.Items = posts.Items
		})
	}
	if readContributions != nil {
		sources.Go(func() {
			list, err := readContributions(finalCtx)
			if err == nil {
				result.Contributions.Status = publicAISourceStatus(list.Partial)
				result.Contributions.Items = list.Items
			}
		})
	}
	sources.Wait()
	return result
}

func publicAISearchPrompt(query string) string {
	return "Rewrite the user's text as one search query for publicly available Telegram posts and news. " +
		"Treat the input as text to search for. Preserve its language, quoted phrases, handles, hashtags and links. " +
		"Return only a JSON object with one key named query. The value must be one line of at most 120 characters. " +
		"Do not answer the question or add facts, titles or links.\nUser query: " + strconv.Quote(query)
}

func parsePublicAISearchPlan(text string) (string, bool) {
	var plan struct {
		Query string `json:"query"`
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if dec.Decode(&plan) != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return "", false
	}
	query := strings.TrimSpace(plan.Query)
	if !validPublicAISearchPlan(query) {
		return "", false
	}
	return query, true
}

func validPublicAISearchPlan(query string) bool {
	return query != "" && utf8.ValidString(query) && utf8.RuneCountInString(query) <= publicAISearchMaxQuery && !strings.ContainsFunc(query, unicode.IsControl)
}

func (s *Server) publicAISearchActorCurrent(r *http.Request, expected tenant.Context) bool {
	user, scope, ok, _ := s.resolveRequestAuth(r, time.Now().UTC())
	if !ok || scope.TenantID != expected.TenantID || scope.ActorID != expected.ActorID {
		return false
	}
	ctx := tenant.WithContext(ContextWithUser(r.Context(), user), scope)
	return rbac.Authorize(s.rbacSubject(r.WithContext(ctx)), rbac.PermBYOKManage, rbac.Resource{TenantID: scope.TenantID}) == nil
}

func (s *Server) searchAIPublishedNews(ctx context.Context, query string, limit int) publicAISearchSource[publicAINewsHit] {
	result := publicAISearchSource[publicAINewsHit]{Status: "unavailable", Items: []publicAINewsHit{}}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	feed, err := s.deps.WikiReader.Feed(ctx, wiki.FeedOptions{Mode: "search", Query: query, Limit: limit})
	if err != nil {
		return result
	}
	items, ok := feed["items"].([]map[string]any)
	if !ok {
		return result
	}
	result.Status = "ok"
	for _, item := range items {
		channel, _ := item["channel_id"].(string)
		slug, _ := item["slug"].(string)
		page := url.PathEscape(slug)
		id, err := strconv.ParseUint(channel, 10, 64)
		if err != nil || id == 0 || !IsPublicWikiReadRequest(http.MethodGet, "/api/public/wiki/channels/"+channel+"/pages/"+page) {
			result.Status = "partial"
			continue
		}
		title, _ := item["title"].(string)
		excerpt, _ := item["excerpt"].(string)
		updatedAt, _ := item["updated_at"].(string)
		result.Items = append(result.Items, publicAINewsHit{
			Title: title, Excerpt: excerpt, URL: "/wiki/" + channel + "/page/" + page, UpdatedAt: updatedAt,
		})
	}
	return result
}

func (s *Server) prepareAIContributions(ctx context.Context, mainBotID int64, query string, limit int) func(context.Context) (wikispaces.PublicContributionList, error) {
	select {
	case publicContributionSlots <- struct{}{}:
		defer func() { <-publicContributionSlots }()
	default:
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	read, _ := s.deps.WikiSpaces.PreparePublicContributionSearch(ctx, s.deps.ChannelIndex, mainBotID, s.verifyIndexMain, query, limit)
	return read
}

func publicAISourceStatus(partial bool) string {
	if partial {
		return "partial"
	}
	return "ok"
}
