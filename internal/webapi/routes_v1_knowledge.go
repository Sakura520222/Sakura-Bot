// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/embedder"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

type privateKnowledge struct {
	resolveEmbedding func(context.Context, knowledgearchive.IndexSettings) (embedder.Config, error)
	indexer          *knowledgearchive.Indexer
	store            vectorstore.Store
	model            vectorstore.Model
	backend          string
}

func (s *Server) vectorReadiness(ctx context.Context) (configured, ready bool) {
	var qdrant *vectorstore.Qdrant
	if s.privateIndex != nil {
		qdrant, _ = s.privateIndex.store.(*vectorstore.Qdrant)
	}
	if qdrant == nil {
		cfg := s.deps.Config
		return cfg != nil && cfg.Env != nil && strings.TrimSpace(cfg.Env.Get(config.KeyQdrantURL)) != "", false
	}
	ping, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return true, qdrant.CheckReady(ping) == nil
}

func newPrivateKnowledge(cfg *config.Config) (*privateKnowledge, error) {
	endpoint := strings.TrimSpace(cfg.Env.Get(config.KeyQdrantURL))
	if (cfg.IsSaaSMode() || cfg.MultiReplicaEnabled()) && endpoint == "" {
		return nil, nil
	}
	retrieval := cfg.RetrievalEnvironment()
	modelID := strings.TrimSpace(retrieval.Get(config.KeyEmbeddingModel))
	if modelID == "" {
		modelID = embedder.DefaultModel
	}
	model := vectorstore.Model{ID: modelID, Dimension: retrieval.EmbeddingDimension()}
	if err := model.Validate(); err != nil {
		return nil, err
	}
	if endpoint != "" {
		store, err := vectorstore.NewQdrant(endpoint, cfg.Env.Get(config.KeyQdrantAPIKey))
		if err != nil {
			return nil, err
		}
		return &privateKnowledge{store: store, model: model, backend: "qdrant"}, nil
	}
	root := filepath.Join(cfg.VectorDBPath(), "private-v1")
	return &privateKnowledge{store: vectorstore.NewLocal(root), model: model, backend: "sqlite"}, nil
}

func (s *Server) registerV1KnowledgeRoutes(mux *http.ServeMux) {
	const path = "/api/v1/communities/{community_id}/managed-chats/{asset_id}/knowledge"
	s.registerSharedKnowledge(mux, path+"/archive")
	mux.HandleFunc("GET "+path, s.handleV1KnowledgeModel)
	mux.HandleFunc("PUT "+path+"/vectors", s.handleV1KnowledgeUpsert)
	mux.HandleFunc("POST "+path+"/search", s.handleV1KnowledgeSearch)
	mux.HandleFunc("DELETE "+path+"/vectors", s.handleV1KnowledgeDelete)
	mux.HandleFunc("GET "+path+"/archive", s.handleV1KnowledgeArchiveState)
	mux.HandleFunc("PUT "+path+"/archive", s.handleV1KnowledgeArchiveSettings)
	mux.HandleFunc("GET "+path+"/sources", s.handleV1KnowledgeSources)
	mux.HandleFunc("GET "+path+"/archive/index", s.handleArchiveIndexState)
	mux.HandleFunc("PUT "+path+"/archive/index", s.handleArchiveIndexSettings)
	mux.HandleFunc("POST "+path+"/archive/search", s.handleArchiveIndexSearch)
	mux.HandleFunc("GET "+path+"/archive/ai", s.handleChannelAIState)
	mux.HandleFunc("PUT "+path+"/archive/ai", s.handleChannelAISettings)
	mux.HandleFunc("POST "+path+"/archive/ai/{operation}", s.handleChannelAI)
}

func (s *Server) managedKnowledgeChat(w http.ResponseWriter, r *http.Request) (*tenant.ManagedChat, bool) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.authorizeManagedChatAccess(w, r) {
		return nil, false
	}
	tc, _ := tenant.FromContext(r.Context())
	if !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) && tc.CommunityRoles[r.PathValue("community_id")] != tenant.RoleCommunityAdmin {
		writeV1Error(w, http.StatusForbidden, "FORBIDDEN", "需要此社区的管理权限", nil)
		return nil, false
	}
	chat, err := s.tenantRepo.GetManagedChat(r.Context(), r.PathValue("asset_id"))
	switch {
	case errors.Is(err, tenantstore.ErrNotFound), err == nil && (chat.CommunityID != r.PathValue("community_id") || !chat.Enabled):
		writeV1Error(w, http.StatusNotFound, "MANAGED_CHAT_NOT_FOUND", "受管会话不存在", nil)
		return nil, false
	case err != nil:
		writeV1Error(w, http.StatusInternalServerError, "CHAT_LOOKUP_FAILED", "读取受管会话失败", nil)
		return nil, false
	}
	return chat, true
}

func (s *Server) privateScope(w http.ResponseWriter, r *http.Request) (vectorstore.Scope, bool) {
	chat, ok := s.managedKnowledgeChat(w, r)
	if !ok {
		return vectorstore.Scope{}, false
	}
	if s.privateIndex == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "PRIVATE_KNOWLEDGE_UNAVAILABLE", "私有知识索引未配置", nil)
		return vectorstore.Scope{}, false
	}
	scope, err := vectorstore.NewScope(r.Context(), chat, s.privateIndex.model)
	if err != nil {
		s.knowledgeError(w, err)
	}
	return scope, err == nil
}

func (s *Server) handleV1KnowledgeModel(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.privateScope(w, r); !ok {
		return
	}
	model := s.privateIndex.model
	writeV1OK(w, http.StatusOK, map[string]any{
		"model": model.ID, "dimension": model.Dimension, "backend": s.privateIndex.backend,
	}, "")
}

func (s *Server) knowledgeError(w http.ResponseWriter, err error) {
	if errors.Is(err, vectorstore.ErrInvalidInput) {
		writeV1Error(w, http.StatusBadRequest, "INVALID_KNOWLEDGE_VECTOR", "私有知识索引参数无效", nil)
		return
	}
	s.logger.Warn("私有知识向量操作失败", "error", err)
	writeV1Error(w, http.StatusServiceUnavailable, "PRIVATE_KNOWLEDGE_UNAVAILABLE", "私有知识索引暂时不可用", nil)
}

func (s *Server) knowledgeBody(w http.ResponseWriter, r *http.Request, body any, model *string, maxBytes int64) bool {
	if err := readJSONStrict(r, body, maxBytes); err != nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "无效的请求格式", nil)
		return false
	}
	if *model != s.privateIndex.model.ID {
		writeV1Error(w, http.StatusBadRequest, "KNOWLEDGE_MODEL_MISMATCH", "向量模型与当前私有索引不一致", nil)
		return false
	}
	return true
}

func (s *Server) handleV1KnowledgeUpsert(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.privateScope(w, r)
	if !ok {
		return
	}
	var body struct {
		Model  string              `json:"model"`
		Points []vectorstore.Point `json:"points"`
	}
	if !s.knowledgeBody(w, r, &body, &body.Model, 4<<20) {
		return
	}
	if !s.trackTenantVectors(w, r) {
		return
	}
	if err := s.privateIndex.store.Upsert(r.Context(), scope, body.Points); err != nil {
		s.knowledgeError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, map[string]int{"written": len(body.Points)}, "")
}

func (s *Server) handleV1KnowledgeSearch(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.privateScope(w, r)
	if !ok {
		return
	}
	var body struct {
		Model  string    `json:"model"`
		Vector []float32 `json:"vector"`
		Limit  int       `json:"limit"`
	}
	if !s.knowledgeBody(w, r, &body, &body.Model, 128<<10) {
		return
	}
	if body.Limit == 0 {
		body.Limit = vectorstore.DefaultSearchSize
	}
	results, err := s.privateIndex.store.Search(r.Context(), scope, body.Vector, body.Limit)
	if err != nil {
		s.knowledgeError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": results}, "")
}

func (s *Server) handleV1KnowledgeDelete(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.privateScope(w, r)
	if !ok {
		return
	}
	var body struct {
		Model string   `json:"model"`
		IDs   []string `json:"ids"`
	}
	if !s.knowledgeBody(w, r, &body, &body.Model, 32<<10) {
		return
	}
	if err := s.privateIndex.store.Delete(r.Context(), scope, body.IDs); err != nil {
		s.knowledgeError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, nil, "")
}
