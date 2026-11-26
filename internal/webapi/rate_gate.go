// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"net/http"
	"strings"
	"time"
)

func (s *Server) allowIP(w http.ResponseWriter, r *http.Request, limiter *IPRateLimiter, group, msg string, now time.Time) bool {
	if limiter == nil {
		writeV1Error(w, 503, "RATE_STORE_UNAVAILABLE", "限流服务暂不可用", nil)
		return false
	}
	ip := s.realClientIP(r)
	var ok bool
	var err error
	if s.deps.RateGate != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		ok, err = s.deps.RateGate.Allow(ctx, group, ip, limiter.limit, time.Duration(limiter.windowSec)*time.Second)
	} else {
		ok = limiter.Allow(ip, now)
	}
	if ok && err == nil {
		return true
	}
	w.Header().Set("Cache-Control", "no-store")
	code, status := "RATE_LIMITED", http.StatusTooManyRequests
	w.Header().Set("Retry-After", "60")
	if err != nil {
		code, status, msg = "RATE_STORE_UNAVAILABLE", http.StatusServiceUnavailable, "限流服务暂不可用"
		w.Header().Set("Retry-After", "3")
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/") {
		writeV1Error(w, status, code, msg, nil)
	} else {
		writeHTTPError(w, status, msg)
	}
	return false
}
