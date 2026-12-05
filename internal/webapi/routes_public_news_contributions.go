// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"net/http"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

const publicNewsContributionsPath = publicNewsFeedPath + "/contributions"

// A public request may need live Telegram verification for several channels.
var publicContributionSlots = make(chan struct{}, 4)

func (s *Server) publicNewsContributions(w http.ResponseWriter, r *http.Request) {
	q := wikiQuery{request: r}
	limit := q.number("limit", 12, 1, wikispaces.MaxPublicContributionItems)
	if !q.valid(w) {
		return
	}
	empty := wikispaces.PublicContributionList{Items: []wikispaces.PublicContribution{}}
	if s.deps.WikiSpaces == nil || s.deps.ChannelIndex == nil {
		writeJSON(w, http.StatusOK, empty)
		return
	}
	mainBotID, ok := tg.BotIDFromToken(s.botToken())
	if !ok || s.deps.DirectBotAPI == nil {
		writeHTTPError(w, http.StatusServiceUnavailable, "暂时无法核对频道供稿")
		return
	}
	select {
	case publicContributionSlots <- struct{}{}:
		defer func() { <-publicContributionSlots }()
	default:
		w.Header().Set("Retry-After", "3")
		writeHTTPError(w, http.StatusServiceUnavailable, "频道供稿核对繁忙，请稍后重试")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	list, err := s.deps.WikiSpaces.PublicContributions(ctx, s.deps.ChannelIndex, mainBotID, s.verifyIndexMain, limit)
	if err != nil {
		s.logger.WarnContext(r.Context(), "频道供稿核对失败", "error", err)
		writeHTTPError(w, http.StatusServiceUnavailable, "暂时无法核对频道供稿")
		return
	}
	writeJSON(w, http.StatusOK, list)
}
