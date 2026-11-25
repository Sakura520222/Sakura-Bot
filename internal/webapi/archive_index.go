// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/embedder"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// OpenArchiveIndex shares the same partition cache between the main worker and WebUI.
func OpenArchiveIndex(cfg *config.Config, db *database.PlatformDB, archive *knowledgearchive.Store, emb *embedder.Generator) (*privateKnowledge, error) {
	index, err := newPrivateKnowledge(cfg)
	if err != nil || index == nil {
		return index, err
	}
	mode := netpolicy.DeployModeSelfHosted
	if cfg.IsSaaSMode() {
		mode = netpolicy.DeployModeSaaS
	}
	vault := billing.NewBYOKStore(db.Scoped(), resolveBYOKKeyRing(cfg, mode), mode)
	index.resolveEmbedding = func(ctx context.Context, settings knowledgearchive.IndexSettings) (embedder.Config, error) {
		id, err := tenant.RequireTenantID(ctx)
		if err != nil {
			return embedder.Config{}, err
		}
		if settings.CredentialID == "" {
			if mode == netpolicy.DeployModeSaaS || id != tenant.DefaultTenantID || emb == nil || !emb.IsAvailable() || settings.Model != index.model {
				return embedder.Config{}, errors.New("tenant embedding credential required")
			}
			return emb.Config(), nil
		}
		if len(settings.CredentialID) != 32 {
			return embedder.Config{}, billing.ErrBYOKNotFound
		}
		base, key, _, err := vault.ResolveDecryptedCredential(ctx, settings.CredentialID)
		if err != nil {
			return embedder.Config{}, err
		}
		// Only the default self-hosted tenant may use internal endpoints.
		base, err = netpolicy.ValidateBYOKEndpoint(base, vault.OutboundMode(id))
		return embedder.Config{APIKey: key, APIBase: base, Model: settings.Model.ID, Dimension: int64(settings.Model.Dimension)}, err
	}
	embed := func(ctx context.Context, settings knowledgearchive.IndexSettings, text string) ([]float32, error) {
		resolved, err := index.resolveEmbedding(ctx, settings)
		if err != nil {
			return nil, err
		}
		tid, _ := tenant.RequireTenantID(ctx)
		client := netpolicy.NewBYOKHTTPClient(vault.OutboundMode(tid), 20*time.Second, nil)
		defer client.CloseIdleConnections()
		return embedder.RequestPrivateVector(ctx, resolved, client, text)
	}
	index.indexer = knowledgearchive.NewIndexer(archive, db, index.store, embed)
	return index, nil
}

func (p *privateKnowledge) RunArchiveWorker(ctx context.Context, logger *slog.Logger) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			worked, err := p.indexer.ProcessOne(ctx)
			delay := 3 * time.Second
			if err != nil && ctx.Err() == nil {
				logger.Warn("私有归档索引暂缓重试", "error", err)
			}
			if worked {
				delay = 150 * time.Millisecond
			}
			timer.Reset(delay)
		}
	}
}

func (p *privateKnowledge) Close() error {
	if closer, ok := p.store.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}

func (s *Server) archiveIndexChat(w http.ResponseWriter, r *http.Request) (*tenant.ManagedChat, bool) {
	tc, _ := tenant.FromContext(r.Context())
	if !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", "使用租户向量化凭据需要租户管理员权限", nil)
		return nil, false
	}
	chat, ok := s.archiveChat(w, r)
	if !ok {
		return nil, false
	}
	if s.privateIndex == nil || s.privateIndex.indexer == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "PRIVATE_KNOWLEDGE_UNAVAILABLE", "私有索引未配置", nil)
		return nil, false
	}
	return chat, true
}

func (s *Server) writeArchiveIndex(w http.ResponseWriter, r *http.Request, state knowledgearchive.IndexState) {
	_, err := s.privateIndex.resolveEmbedding(r.Context(), knowledgearchive.IndexSettings{Model: s.privateIndex.model})
	writeV1OK(w, http.StatusOK, struct {
		knowledgearchive.IndexState
		DefaultModel vectorstore.Model `json:"default_embedding"`
		AllowDefault bool              `json:"allow_default"`
	}{state, s.privateIndex.model, err == nil}, "")
}

func (s *Server) handleArchiveIndexState(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.archiveIndexChat(w, r)
	if !ok {
		return
	}
	state, err := s.privateIndex.indexer.State(r.Context(), *chat)
	if err != nil {
		s.archiveError(w, err)
		return
	}
	s.writeArchiveIndex(w, r, state)
}

func (s *Server) handleArchiveIndexSettings(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.archiveIndexChat(w, r)
	if !ok {
		return
	}
	var body struct {
		knowledgearchive.IndexSettings
		Enabled *bool `json:"enabled"`
	}
	if err := readJSONStrict(r, &body, 4096); err != nil || body.Enabled == nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "请提供索引开关", nil)
		return
	}
	if *body.Enabled {
		if !s.trackTenantVectors(w, r) {
			return
		}
		if body.Model == (vectorstore.Model{}) {
			body.Model = s.privateIndex.model
		}
		if err := body.Model.Validate(); err != nil {
			s.knowledgeError(w, err)
			return
		}
		if _, err := s.privateIndex.resolveEmbedding(r.Context(), body.IndexSettings); err != nil {
			writeV1Error(w, http.StatusBadRequest, "ARCHIVE_EMBEDDING_UNAVAILABLE", "请选择可用的租户嵌入凭据和模型", nil)
			return
		}
	}
	state, err := s.privateIndex.indexer.Configure(r.Context(), *chat, body.IndexSettings, *body.Enabled)
	if err != nil {
		s.archiveError(w, err)
		return
	}
	s.recordAudit(r, "knowledge.archive.index", chat.ID, "", true, "已更新频道语义索引配置", 0)
	s.writeArchiveIndex(w, r, state)
}

func (s *Server) handleArchiveIndexSearch(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.archiveIndexChat(w, r)
	if !ok {
		return
	}
	var body struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := readJSONStrict(r, &body, 8192); err != nil {
		writeV1Error(w, 400, "INVALID_JSON", "无效的检索请求", nil)
		return
	}
	if body.Limit == 0 {
		body.Limit = 10
	}
	hits, err := s.privateIndex.indexer.Search(r.Context(), *chat, body.Query, body.Limit)
	if errors.Is(err, knowledgearchive.ErrArchiveIndexDisabled) {
		writeV1Error(w, 409, "ARCHIVE_INDEX_DISABLED", "该频道未开启语义索引", nil)
		return
	}
	if err != nil {
		s.knowledgeError(w, err)
		return
	}
	writeV1OK(w, 200, map[string]any{"items": hits}, "")
}
