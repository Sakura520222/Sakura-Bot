// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
)

func (s *Server) edgeForwardFile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	id, job := r.PathValue("device"), r.PathValue("job")
	op := "forward-file/" + job
	relay, dist, media := s.deps.EdgeRelay, s.deps.Distribution, s.deps.MediaAssets
	if relay == nil || dist == nil || media == nil || !edgerelay.ID.MatchString(id) || !edgerelay.ID.MatchString(job) ||
		r.URL.EscapedPath() != edgerelay.Prefix+id+"/"+op || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	if !s.isRequestHTTPS(r) {
		writeV1Error(w, 403, "HTTPS_REQUIRED", "Edge Relay requires HTTPS", nil)
		return
	}
	if !s.edgeRL.Allow(s.realClientIP(r), time.Now()) {
		w.Header().Set("Retry-After", "5")
		writeV1Error(w, 429, "EDGE_BUSY", "设备请求过于频繁", nil)
		return
	}
	p, _, digest, err := relay.AuthenticateBodyHeader(r.Context(), id, op, r.Header)
	if err != nil {
		edgeError(w, err)
		return
	}
	select {
	case s.mediaIO <- struct{}{}:
		defer func() { <-s.mediaIO }()
	default:
		w.Header().Set("Retry-After", "5")
		writeV1Error(w, 429, "EDGE_BUSY", "附件处理繁忙", nil)
		return
	}
	upload, err := relay.BeginForwardFile(r.Context(), p, job, dist)
	if err != nil {
		edgeError(w, err)
		return
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer cancel()
		relay.AbortForwardFile(ctx, p, upload)
	}()
	limit := upload.Limit() + edgerelay.ForwardFileNameLimit + 1
	if r.ContentLength <= 0 || r.ContentLength > limit {
		writeV1Error(w, 413, "EDGE_TOO_LARGE", "附件大小超出当前租约限制", nil)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil || int64(len(raw)) != r.ContentLength {
		edgeError(w, edgerelay.ErrInput)
		return
	}
	if edgerelay.Hash(raw) != digest {
		edgeError(w, edgerelay.ErrAuth)
		return
	}
	i := bytes.IndexByte(raw[:min(len(raw), edgerelay.ForwardFileNameLimit+1)], 0)
	if i < 1 || !utf8.Valid(raw[:i]) || len(raw)-i-1 == 0 || int64(len(raw)-i-1) > upload.Limit() {
		edgeError(w, edgerelay.ErrInput)
		return
	}
	edgeResult(w, nil, relay.FinishForwardFile(r.Context(), p, upload, string(raw[:i]), raw[i+1:], dist, media))
}
