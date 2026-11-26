// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelidentity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var mappingAssetID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var mappingPublicID = regexp.MustCompile(`^[0-9a-f]{12}4[0-9a-f]{3}[89ab][0-9a-f]{15}$`)
var mappingVersion = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Server) handleChannelMappings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tc, _ := tenant.FromContext(r.Context())
	if !channelidentity.CanConfirm(tc) {
		writeV1Error(w, 403, "ORIGINAL_OWNER_REQUIRED", "仅原租户所有者可确认历史频道", nil)
		return
	}
	if s.deps.DB == nil || s.deps.DB.DB == nil {
		writeV1Error(w, 503, "MAPPING_UNAVAILABLE", "频道映射数据库暂不可用", nil)
		return
	}
	db := s.deps.DB.DB
	ctx := r.Context()
	if r.Method == "PUT" {
		id := r.PathValue("id")
		var body struct {
			Version string `json:"version"`
			Asset   string `json:"managed_chat_id"`
		}
		if !mappingPublicID.MatchString(id) || readJSONStrict(r, &body, 1024) != nil || !mappingAssetID.MatchString(body.Asset) || !mappingVersion.MatchString(body.Version) {
			writeV1Error(w, 400, "INVALID_MAPPING", "请选择待确认项及有效的受管资产", nil)
			return
		}
		err := channelidentity.Confirm(ctx, db, id, body.Version, body.Asset)
		switch {
		case err == nil:
			writeV1OK(w, 200, map[string]string{"status": "linked"}, "")
		case errors.Is(err, channelidentity.ErrOwnerRequired):
			writeV1Error(w, 403, "ORIGINAL_OWNER_REQUIRED", "原租户所有者权限已变更", nil)
		case errors.Is(err, channelidentity.ErrPendingChanged):
			writeV1Error(w, 409, "MAPPING_CHANGED", "频道映射已变更，请刷新列表", nil)
		case errors.Is(err, channelidentity.ErrAssetUnavailable):
			writeV1Error(w, 409, "ASSET_UNAVAILABLE", "所选资产已停用或不可用于当前租户", nil)
		default:
			writeV1Error(w, 503, "MAPPING_UNAVAILABLE", "暂时无法确认频道映射", nil)
		}
		return
	}
	q := r.URL.Query()
	limit := 25
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > 100 {
			writeV1Error(w, 400, "INVALID_PAGE", "分页参数无效", nil)
			return
		}
		limit = n
	}
	if strings.HasSuffix(r.URL.Path, "/assets") {
		after, search := q.Get("after"), strings.TrimSpace(q.Get("q"))
		if after != "" && !mappingAssetID.MatchString(after) || len(search) > 64 {
			writeV1Error(w, 400, "INVALID_PAGE", "资产查询参数无效", nil)
			return
		}
		items, more, err := channelidentity.Choices(ctx, db, after, search, limit)
		if err != nil {
			writeV1Error(w, 503, "MAPPING_UNAVAILABLE", "暂时无法读取资产", nil)
			return
		}
		writeV1OK(w, 200, map[string]any{"items": items, "more": more}, "")
		return
	}
	after := q.Get("after")
	if q.Has("after") && !mappingPublicID.MatchString(after) {
		writeV1Error(w, 400, "INVALID_PAGE", "分页参数无效", nil)
		return
	}
	items, more, err := channelidentity.Pending(ctx, db, after, limit)
	if errors.Is(err, channelidentity.ErrInvalidCursor) {
		writeV1Error(w, 400, "INVALID_PAGE", "分页参数无效", nil)
		return
	}
	if err != nil {
		writeV1Error(w, 503, "MAPPING_UNAVAILABLE", "暂时无法读取待确认频道", nil)
		return
	}
	writeV1OK(w, 200, map[string]any{"items": items, "more": more}, "")
}
