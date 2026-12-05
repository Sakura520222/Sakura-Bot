// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func (s *Server) edgeIndexHistoryStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !s.indexManager(w, r) {
		return
	}
	if !s.isRequestHTTPS(r) {
		writeV1Error(w, 403, "HTTPS_REQUIRED", "Edge Relay 需要 HTTPS", nil)
		return
	}
	st := s.deps.EdgeRelay
	if st == nil {
		edgeError(w, edgerelay.ErrUpstream)
		return
	}
	var input struct {
		Device   string `json:"device_id"`
		Days     int    `json:"days"`
		Max      int    `json:"max_messages"`
		Consent  bool   `json:"consent"`
		Revision int64  `json:"index_revision"`
	}
	if readJSONStrict(r, &input, 4096) != nil {
		edgeError(w, edgerelay.ErrInput)
		return
	}
	asset := r.PathValue("asset_id")
	id, err := st.StartIndexHistory(r.Context(), input.Device, r.PathValue("community_id"), asset, input.Days, input.Max, input.Consent, input.Revision, s.edgeIndexHistoryHooks())
	if err == nil {
		s.recordAudit(r, "edge.index_history", id, asset, true, "已授权设备回填频道索引", 0)
	}
	edgeResult(w, map[string]string{"id": id}, err)
}

func edgeIndexHistoryScope(ctx context.Context, chat tenant.ManagedChat) (context.Context, tenant.Context, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil || tc.TenantID != chat.TenantID || tc.ActorID == "" || chat.CommunityID == "" ||
		tc.CommunityID != "" && tc.CommunityID != chat.CommunityID {
		return ctx, tc, edgerelay.ErrDenied
	}
	tc.CommunityID = chat.CommunityID
	return tenant.WithContext(ctx, tc), tc, nil
}

func edgeIndexHistoryError(err error) error {
	switch {
	case errors.Is(err, channelindex.ErrInactive), errors.Is(err, channelindex.ErrForbidden),
		errors.Is(err, channelindex.ErrMissing), errors.Is(err, channelindex.ErrTelegram), errors.Is(err, channelindex.ErrConflict):
		return edgerelay.ErrDenied
	case errors.Is(err, channelindex.ErrInvalid):
		return edgerelay.ErrInput
	default:
		return err
	}
}

func edgeIndexHistoryPin(scope tenant.Context, deviceOwner int64, enrollment channelindex.Enrollment) (edgerelay.IndexHistoryPin, error) {
	if enrollment.CreatorUserID != scope.ActorID || deviceOwner <= 0 || enrollment.CreatorTelegramID != deviceOwner {
		return edgerelay.IndexHistoryPin{}, edgerelay.ErrDenied
	}
	return edgerelay.IndexHistoryPin{MainBotID: enrollment.MainBotID, Revision: enrollment.Revision, Generation: enrollment.StartedAt}, nil
}

func (s *Server) edgeIndexHistoryHooks() edgerelay.IndexHistoryHooks {
	store, archive, bot := s.deps.ChannelIndex, s.deps.KnowledgeArchive, s.mainIndexHistoryReader()
	if store == nil || archive == nil || bot == nil {
		return edgerelay.IndexHistoryHooks{}
	}
	authorize := func(ctx context.Context, chat tenant.ManagedChat, deviceOwner int64) (edgerelay.IndexHistoryPin, error) {
		ctx, scope, err := edgeIndexHistoryScope(ctx, chat)
		if err != nil {
			return edgerelay.IndexHistoryPin{}, err
		}
		main, ok := tg.BotIDFromToken(s.botToken())
		if !ok || !bot.IsConnected() || bot.SelfID() != main {
			return edgerelay.IndexHistoryPin{}, edgerelay.ErrUpstream
		}
		enrollment, err := store.Admit(ctx, chat, main, false, s.verifyIndexMain)
		if err != nil {
			return edgerelay.IndexHistoryPin{}, edgeIndexHistoryError(err)
		}
		return edgeIndexHistoryPin(scope, deviceOwner, enrollment)
	}
	return edgerelay.IndexHistoryHooks{
		Authorize: authorize,
		Verify: func(ctx context.Context, chat tenant.ManagedChat, deviceOwner int64, ids []int64) (edgerelay.IndexHistoryPin, []knowledgearchive.Mutation, error) {
			if len(ids) == 0 {
				pin, err := authorize(ctx, chat, deviceOwner)
				return pin, nil, err
			}
			ctx, scope, err := edgeIndexHistoryScope(ctx, chat)
			if err != nil {
				return edgerelay.IndexHistoryPin{}, nil, err
			}
			enrollment, items, err := s.verifyChannelIndexHistory(ctx, chat, deviceOwner, ids)
			if err != nil {
				return edgerelay.IndexHistoryPin{}, nil, edgeIndexHistoryError(err)
			}
			pin, err := edgeIndexHistoryPin(scope, deviceOwner, enrollment)
			return pin, items, err
		},
		Gate: func(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, pin edgerelay.IndexHistoryPin, deviceOwner int64) error {
			ctx, scope, err := edgeIndexHistoryScope(ctx, chat)
			if err != nil {
				return err
			}
			main, ok := tg.BotIDFromToken(s.botToken())
			if !ok || main != pin.MainBotID {
				return edgerelay.ErrDenied
			}
			enrollment, err := store.GateCurrent(ctx, tx, chat, main, false)
			if err != nil {
				return edgeIndexHistoryError(err)
			}
			current, err := edgeIndexHistoryPin(scope, deviceOwner, enrollment)
			if err != nil || current != pin {
				return edgerelay.ErrDenied
			}
			return nil
		},
		Import: func(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, input knowledgearchive.VerifiedIndexHistory) (int, error) {
			ctx, _, err := edgeIndexHistoryScope(ctx, chat)
			if err != nil {
				return 0, err
			}
			return archive.ImportVerifiedIndexHistory(ctx, tx, chat, input)
		},
	}
}
