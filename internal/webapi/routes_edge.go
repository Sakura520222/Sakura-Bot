// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func (s *Server) registerEdge(mux *http.ServeMux) {
	const base = "/api/v1/telegram/edge-devices"
	for _, pat := range []string{"GET " + base, "POST " + base, "POST " + base + "/{device}/confirm", "DELETE " + base + "/{device}", "GET " + base + "/{device}/history", "DELETE " + base + "/{device}/history/{job}", "POST /api/v1/communities/{community_id}/managed-chats/{asset_id}/edge-history"} {
		mux.HandleFunc(pat, s.edgeConsole)
	}
	mux.HandleFunc("POST /api/v1/communities/{community_id}/managed-chats/{asset_id}/edge-index-history", s.edgeIndexHistoryStart)
	mux.HandleFunc("POST "+edgerelay.Prefix+"{device}/{operation}", s.edgeAgent)
	mux.HandleFunc("POST "+edgerelay.Prefix+"{device}/forward-file/{job}", s.edgeForwardFile)
}
func edgeJSON(raw []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if e := d.Decode(dst); e != nil {
		return edgerelay.ErrInput
	}
	if d.Decode(new(any)) != io.EOF {
		return edgerelay.ErrInput
	}
	return nil
}
func edgeError(w http.ResponseWriter, e error) {
	switch {
	case errors.Is(e, edgerelay.ErrAuth):
		writeV1Error(w, 401, "EDGE_AUTH", "设备认证无效", nil)
	case errors.Is(e, edgerelay.ErrDenied):
		writeV1Error(w, 403, "EDGE_DENIED", "需要已关联的本人 Telegram 身份、现行设备授权和目标频道管理权", nil)
	case errors.Is(e, edgerelay.ErrInput):
		writeV1Error(w, 422, "EDGE_INVALID", "设备或回填请求无效", nil)
	case errors.Is(e, edgerelay.ErrConflict):
		writeV1Error(w, 409, "EDGE_STALE", "设备或任务状态已改变", nil)
	case errors.Is(e, billing.ErrEntitlementExceeded), errors.Is(e, billing.ErrSubscriptionReadOnly):
		writeV1Error(w, 403, "EDGE_PLAN", "当前套餐未启用 Edge Relay", nil)
	default:
		writeV1Error(w, 503, "EDGE_UNAVAILABLE", "Edge Relay 暂不可用", nil)
	}
}
func edgeResult(w http.ResponseWriter, r any, e error) {
	if e != nil {
		edgeError(w, e)
		return
	}
	writeV1OK(w, 200, r, "")
}
func (s *Server) edgeTelegram(ctx context.Context, ch tenant.ManagedChat, expected int64) error {
	if s.deps.DirectBotAPI == nil || s.tenantRepo == nil {
		return edgerelay.ErrUpstream
	}
	token := s.botToken()
	id, e := s.tenantRepo.BoundCustomBot(ctx, ch.ID)
	if e != nil {
		return edgerelay.ErrUpstream
	}
	if id != "" {
		if s.deps.CustomBots == nil {
			return edgerelay.ErrDenied
		}
		_, credential, e := s.deps.CustomBots.Binding(ctx, id)
		if e != nil {
			return edgerelay.ErrDenied
		}
		token = credential
	}
	botID, ok := tg.BotIDFromToken(token)
	if !ok {
		return edgerelay.ErrUpstream
	}
	checkError := func(e error) error {
		var api *tg.BotAPIError
		if errors.As(e, &api) && (api.ErrorCode == 400 || api.ErrorCode == 403) {
			return edgerelay.ErrDenied
		}
		return edgerelay.ErrUpstream
	}
	info, e := s.deps.DirectBotAPI.GetChat(ctx, token, ch.TelegramChatID)
	if e != nil {
		return checkError(e)
	}
	if info == nil || info.ID != ch.TelegramChatID || info.Type != "channel" || info.HasProtectedContent {
		return edgerelay.ErrDenied
	}
	for _, uid := range []int64{botID, expected} {
		member, e := s.deps.DirectBotAPI.GetChatMember(ctx, token, ch.TelegramChatID, uid)
		if e != nil {
			return checkError(e)
		}
		if member == nil || !mapTelegramMemberStatus(member).IsAdmin() {
			return edgerelay.ErrDenied
		}
		exact := member.Owner != nil && member.Owner.User != nil && member.Owner.User.ID == uid || member.Administrator != nil && member.Administrator.User.ID == uid
		if !exact {
			return edgerelay.ErrDenied
		}
	}
	return nil
}
func (s *Server) edgeConsole(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	u, ok := UserFromContext(r.Context())
	tc, _ := tenant.FromContext(r.Context())
	if !ok || u.CSRFToken == "" || !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) {
		edgeError(w, edgerelay.ErrDenied)
		return
	}
	st := s.deps.EdgeRelay
	id := r.PathValue("device")
	if r.Pattern == "GET /api/v1/telegram/edge-devices" {
		rows := []edgerelay.Device{}
		eligible := false
		if st != nil {
			var e error
			rows, e = st.List(r.Context())
			if e != nil {
				edgeError(w, e)
				return
			}
			if s.billingSvc != nil {
				e = s.billingSvc.CheckResourceEntitlement(r.Context(), "edge_relay", 1)
				if e != nil && !errors.Is(e, billing.ErrEntitlementExceeded) && !errors.Is(e, billing.ErrSubscriptionReadOnly) {
					edgeError(w, e)
					return
				}
				eligible = e == nil
			}
		}
		edgeResult(w, map[string]any{"enabled": st != nil, "eligible": eligible, "items": rows}, nil)
		return
	}
	if st == nil {
		edgeError(w, edgerelay.ErrUpstream)
		return
	}
	if !s.isRequestHTTPS(r) {
		writeV1Error(w, 403, "HTTPS_REQUIRED", "Edge Relay 需要 HTTPS", nil)
		return
	}
	body := func(v any) bool {
		if e := readJSONStrict(r, v, 4096); e != nil {
			edgeError(w, edgerelay.ErrInput)
			return false
		}
		return true
	}
	switch r.Pattern {
	case "POST /api/v1/telegram/edge-devices":
		var b struct {
			Name    string `json:"name"`
			Days    int    `json:"days"`
			Consent bool   `json:"consent"`
		}
		if !body(&b) {
			return
		}
		p, e := st.Pair(r.Context(), b.Name, b.Days, b.Consent)
		if e == nil {
			s.recordAudit(r, "edge.pair", p.Device.ID, "", true, "已创建一次性设备认领码", 0)
		}
		edgeResult(w, p, e)
	case "POST /api/v1/telegram/edge-devices/{device}/confirm":
		var b struct {
			Fingerprint string `json:"fingerprint"`
		}
		if !body(&b) {
			return
		}
		e := st.Confirm(r.Context(), id, b.Fingerprint)
		if e == nil {
			s.recordAudit(r, "edge.confirm", id, "", true, "已确认设备公钥", 0)
		}
		edgeResult(w, nil, e)
	case "DELETE /api/v1/telegram/edge-devices/{device}":
		e := st.Revoke(r.Context(), id)
		if e == nil {
			s.recordAudit(r, "edge.revoke", id, "", true, "已撤销设备授权", 0)
		}
		edgeResult(w, nil, e)
	case "GET /api/v1/telegram/edge-devices/{device}/history":
		v, e := st.Jobs(r.Context(), id)
		edgeResult(w, map[string]any{"items": v}, e)
	case "DELETE /api/v1/telegram/edge-devices/{device}/history/{job}":
		edgeResult(w, nil, st.Cancel(r.Context(), id, r.PathValue("job")))
	default:
		var b struct {
			Device  string `json:"device_id"`
			Days    int    `json:"days"`
			Max     int    `json:"max_messages"`
			Consent bool   `json:"consent"`
		}
		if !body(&b) {
			return
		}
		key, e := st.Start(r.Context(), b.Device, r.PathValue("community_id"), r.PathValue("asset_id"), b.Days, b.Max, b.Consent, s.edgeTelegram)
		if e == nil {
			s.recordAudit(r, "edge.history", b.Device, r.PathValue("asset_id"), true, "已授权设备回填", 0)
		}
		edgeResult(w, map[string]string{"id": key}, e)
	}
}
func (s *Server) edgeAgent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	id, op := r.PathValue("device"), r.PathValue("operation")
	if s.deps.EdgeRelay == nil || !edgerelay.ID.MatchString(id) || r.URL.EscapedPath() != edgerelay.Prefix+id+"/"+op || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	switch op {
	case "claim", "hello", "rotate", "poll", "guard", "page", "fail", "unlink":
	case "forward-poll", "forward-guard", "forward-page", "forward-watch", "forward-wake":
		if s.deps.Distribution == nil {
			http.NotFound(w, r)
			return
		}
	default:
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
	limit := int64(8192)
	st := s.deps.EdgeRelay
	var p edgerelay.Principal
	var info edgerelay.Info
	var digest string
	if op == "page" {
		limit = edgerelay.MaxBody
	}
	if op == "forward-page" {
		var err error
		p, info, digest, err = st.AuthenticateBodyHeader(r.Context(), id, op, r.Header)
		if err != nil {
			edgeError(w, err)
			return
		}
		limit = edgerelay.MaxForwardPage
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	raw, e := io.ReadAll(r.Body)
	if e != nil {
		var big *http.MaxBytesError
		if errors.As(e, &big) {
			writeV1Error(w, 413, "EDGE_TOO_LARGE", "单页内容过大", nil)
		} else {
			edgeError(w, edgerelay.ErrInput)
		}
		return
	}
	if digest != "" && edgerelay.Hash(raw) != digest {
		edgeError(w, edgerelay.ErrAuth)
		return
	}
	decode := func(v any) bool {
		if e := edgeJSON(raw, v); e != nil {
			edgeError(w, e)
			return false
		}
		return true
	}
	if op == "claim" {
		var b edgerelay.Claim
		if !decode(&b) {
			return
		}
		info, e := st.Claim(r.Context(), id, b)
		edgeResult(w, info, e)
		return
	}
	if digest == "" {
		p, info, e = st.Authenticate(r.Context(), id, op, r.Header, raw)
		if e != nil {
			edgeError(w, e)
			return
		}
	}
	switch op {
	case "hello":
		var b struct{}
		if !decode(&b) {
			return
		}
		edgeResult(w, info, nil)
	case "unlink":
		var b struct{}
		if !decode(&b) {
			return
		}
		edgeResult(w, nil, st.Unlink(r.Context(), p))
	case "rotate":
		var b edgerelay.Rotation
		if !decode(&b) {
			return
		}
		edgeResult(w, nil, st.Rotate(r.Context(), p, b))
	case "poll":
		var b struct {
			Instance string `json:"instance"`
		}
		if !decode(&b) {
			return
		}
		j, e := st.Pull(r.Context(), p, b.Instance, s.edgeTelegram, s.edgeIndexHistoryHooks())
		if j != nil && r.Header.Get(edgerelay.HistoryCreatedHeader) != "1" {
			j.CreatedMS = 0 // Older clients reject new response fields.
		}
		edgeResult(w, map[string]any{"work": j}, e)
	case "guard":
		var b edgerelay.Lease
		if !decode(&b) {
			return
		}
		j, e := st.Guard(r.Context(), p, b)
		edgeResult(w, map[string]any{"lease_until": j.Until}, e)
	case "page":
		var b edgerelay.Report
		if !decode(&b) {
			return
		}
		edgeResult(w, nil, st.Report(r.Context(), p, b, edgerelay.Hash(raw), s.edgeTelegram, s.edgeIndexHistoryHooks()))
	case "fail":
		var b struct {
			edgerelay.Lease
			Reason string `json:"reason"`
			Wait   int64  `json:"wait_seconds"`
		}
		if !decode(&b) {
			return
		}
		edgeResult(w, nil, st.Fail(r.Context(), p, b.Lease, b.Reason, b.Wait))
	case "forward-poll":
		var b struct {
			Instance string `json:"instance"`
		}
		if !decode(&b) {
			return
		}
		bot, ok := tg.BotIDFromToken(s.botToken())
		if !ok {
			http.NotFound(w, r)
			return
		}
		j, err := st.PullForward(r.Context(), p, b.Instance, s.deps.Distribution, bot, s.deps.MediaAssets)
		edgeResult(w, map[string]any{"work": j}, err)
	case "forward-guard":
		var b edgerelay.Lease
		if decode(&b) {
			edgeResult(w, nil, st.GuardForward(r.Context(), p, b, s.deps.Distribution))
		}
	case "forward-watch":
		var b struct{}
		if decode(&b) {
			sources, err := st.ForwardSources(r.Context(), p)
			edgeResult(w, map[string]any{"sources": sources}, err)
		}
	case "forward-wake":
		var b map[int64]int64
		if !decode(&b) {
			return
		}
		bot, ok := tg.BotIDFromToken(s.botToken())
		if !ok {
			http.NotFound(w, r)
			return
		}
		edgeResult(w, nil, st.WakeForward(r.Context(), p, bot, b, s.deps.Distribution))
	case "forward-page":
		var b edgerelay.ForwardReport
		if decode(&b) {
			edgeResult(w, nil, st.ReportForward(r.Context(), p, b, s.deps.Distribution))
		}
	}
}
