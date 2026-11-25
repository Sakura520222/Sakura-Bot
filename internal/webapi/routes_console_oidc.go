// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

var consoleWikiProposal = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (s *Server) consoleOIDCReady(r *http.Request) bool {
	return s.identitySvc != nil && s.deps.WikiAccounts != nil && s.isRequestHTTPS(r) && s.wikiLoginOnHost(r) != nil
}

// Hosted operators explicitly designate control-plane owners. Self-hosted installations
// can continue using their existing administrator designation.
func (s *Server) isConsoleTelegramOwner(id int64) bool {
	if id <= 0 || s.deps.Config == nil || s.deps.Config.Env == nil {
		return false
	}
	list, explicit := s.deps.Config.Env.Lookup("PLATFORM_OWNER_TELEGRAM_IDS")
	if !explicit && s.deployMode() == deployModeSelfHosted {
		return s.deps.Config.IsAdmin(id)
	}
	for _, item := range strings.Split(list, ",") {
		if strings.TrimSpace(item) == strconv.FormatInt(id, 10) {
			return true
		}
	}
	return false
}

func (s *Server) consoleOwnerAuthorized(r *http.Request, p *identity.Principal) bool {
	if !p.IsPlatformOwner {
		return true
	}
	tg, err := s.identitySvc.ConfiguredOwnerID(r.Context(), p.UserID)
	return err == nil && (tg == 0 || s.isConsoleTelegramOwner(tg))
}

func (s *Server) startConsoleOIDC(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.consoleOIDCReady(r) {
		writeV1Error(w, http.StatusServiceUnavailable, "OIDC_UNAVAILABLE", "当前站点未配置 Telegram 登录", nil)
		return
	}
	cfg := s.wikiLoginOnHost(r)
	if cfg == nil || r.Header.Get("Origin") != cfg.Origin {
		writeV1Error(w, http.StatusForbidden, "OIDC_ORIGIN_REJECTED", "请从控制台发起授权", nil)
		return
	}
	if !s.authLoginRL.Allow(s.realClientIP(r), time.Now().UTC()) {
		w.Header().Set("Retry-After", "60")
		writeV1Error(w, http.StatusTooManyRequests, "RATE_LIMITED", "请稍后重试", nil)
		return
	}
	var body struct {
		InviteCode   string `json:"invite_code"`
		Password     string `json:"password"`
		WikiProposal string `json:"wiki_proposal"`
	}
	if err := readJSONStrict(r, &body, 1024); err != nil || len(body.InviteCode) > 64 || (body.WikiProposal != "" && !consoleWikiProposal.MatchString(body.WikiProposal)) {
		writeV1Error(w, http.StatusBadRequest, "INVALID_INPUT", "登录请求无效", nil)
		return
	}
	intent := wiki.ConsoleLoginIntent{InviteCode: strings.TrimSpace(body.InviteCode), WikiProposal: body.WikiProposal}
	if r.URL.Path == "/api/v1/auth/telegram/link" {
		p, err := s.identitySvc.VerifyAccessSession(r.Context(), wikiCookie(r, cookieNameHTTPS))
		if err != nil || !s.consoleOwnerAuthorized(r, p) {
			writeV1Error(w, http.StatusUnauthorized, "LOCAL_SESSION_REQUIRED", "请先使用平台账号登录", nil)
			return
		}
		ok, err := s.identitySvc.CanLinkTelegram(r.Context(), p.UserID)
		if err != nil {
			writeV1Error(w, http.StatusServiceUnavailable, "OIDC_STORE_UNAVAILABLE", "暂时无法读取账号关联", nil)
			return
		}
		if !ok {
			writeV1Error(w, http.StatusConflict, "TELEGRAM_LINK_UNAVAILABLE", "此账号无法再关联 Telegram", nil)
			return
		}
		if err := s.identitySvc.ConfirmLocalPassword(r.Context(), p.UserID, body.Password); err != nil {
			if errors.Is(err, identity.ErrInvalidCredentials) {
				writeV1Error(w, http.StatusForbidden, "PASSWORD_INCORRECT", "请确认当前平台账号密码", nil)
			} else {
				writeV1Error(w, http.StatusServiceUnavailable, "OIDC_STORE_UNAVAILABLE", "暂时无法验证密码", nil)
			}
			return
		}
		intent = wiki.ConsoleLoginIntent{LinkSessionID: p.SessionID}
	}
	state, nonce, verifier, browser, err := s.deps.WikiAccounts.BeginConsoleLogin(r.Context(), wikiCookie(r, wiki.CookieBrowser), *cfg, intent)
	if err != nil {
		writeV1Error(w, http.StatusServiceUnavailable, "OIDC_STORE_UNAVAILABLE", "暂时无法开始 Telegram 授权", nil)
		return
	}
	setWikiCookie(w, wiki.CookieBrowser, browser, wiki.FlowTTLSeconds)
	writeV1OK(w, http.StatusOK, map[string]string{"authorization_url": wiki.AuthorizationURL(*cfg, state, nonce, verifier)}, "")
}

func (s *Server) consoleOIDCCallback(w http.ResponseWriter, r *http.Request, cfg wiki.LoginConfig, flow *wiki.LoginFlow) {
	intent := flow.Console
	result := url.Values{}
	if intent.LinkSessionID != "" {
		result.Set("link_telegram", "1")
	}
	fail := func(reason string) {
		result.Set("telegram_error", reason)
		http.Redirect(w, r, cfg.Origin+"/login?"+result.Encode(), http.StatusSeeOther)
	}
	params := r.URL.Query()
	if params.Get("error") == "access_denied" {
		fail("cancelled")
		return
	}
	code := params.Get("code")
	if !s.consoleOIDCReady(r) || params.Has("error") || len(params["code"]) != 1 || code == "" || len(code) > 2048 {
		fail("failed")
		return
	}
	tg, err := wiki.ExchangeCode(r.Context(), cfg, code, flow.Verifier, flow.Nonce)
	if err != nil {
		fail("failed")
		return
	}
	if err := s.deps.WikiAccounts.MatchExistingTelegramSubject(r.Context(), *tg); err != nil {
		fail("unavailable")
		return
	}
	s.finishConsoleOIDC(w, r, cfg, *intent, *tg, fail)
}

func (s *Server) finishConsoleOIDC(w http.ResponseWriter, r *http.Request, cfg wiki.LoginConfig, intent wiki.ConsoleLoginIntent, tg wiki.TelegramIdentity, fail func(string)) {
	ctx := r.Context()
	p := identity.TelegramOIDCProfile{TelegramID: tg.TelegramID, Subject: string(tg.Subject), Username: tg.Username, DisplayName: tg.DisplayName, IsPlatformOwner: s.isConsoleTelegramOwner(tg.TelegramID)}
	if intent.LinkSessionID != "" {
		err := s.identitySvc.LinkTelegram(ctx, intent.LinkSessionID, wikiCookie(r, cookieNameHTTPS), p)
		switch {
		case err == nil:
			http.Redirect(w, r, cfg.Origin+"/login?telegram_linked=1", http.StatusSeeOther)
		case errors.Is(err, identity.ErrTelegramAlreadyLinked):
			fail("conflict")
		case errors.Is(err, identity.ErrSessionInvalid):
			fail("expired")
		default:
			fail("failed")
		}
		return
	}
	principal, err := s.identitySvc.ResolveTelegramLogin(ctx, p, intent.InviteCode)
	if errors.Is(err, identity.ErrInvalidInviteCode) {
		fail("invite")
		return
	}
	if err != nil {
		fail("unavailable")
		return
	}
	sess, err := s.identitySvc.IssueSessionForPrincipal(ctx, *principal, s.realClientIP(r), r.UserAgent())
	if err != nil {
		fail("failed")
		return
	}
	s.setSessionCookie(w, r, sess.AccessToken, int(identity.AccessTokenTTL.Seconds()))
	s.setRefreshCookie(w, r, sess.RefreshToken, int(identity.RefreshTokenTTL.Seconds()))
	target := "/login"
	if consoleWikiProposal.MatchString(intent.WikiProposal) {
		target += "?wiki_proposal=" + intent.WikiProposal
	}
	http.Redirect(w, r, cfg.Origin+target, http.StatusSeeOther)
}
