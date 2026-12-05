// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
)

const domainVerifierCookie = "__Host-sakura-wiki-proof"
const domainReaderCookie = "__Host-sakura-wiki-reader"

type domainReaderKey struct{}

func wikiRequestHost(r *http.Request) string {
	host := strings.ToLower(r.Host)
	if hostname, port, err := net.SplitHostPort(host); err == nil && port == "443" {
		return hostname
	}
	return host
}

func (s *Server) domainOrigin() *url.URL {
	if s.deps.Config == nil || s.deps.Config.Env == nil || !s.deps.Config.IsSaaSMode() {
		return nil
	}
	u, e := url.Parse(strings.TrimSpace(s.deps.Config.Env.Get("SAKURA_WIKI_PLATFORM_ORIGIN")))
	if e != nil || u == nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return nil
	}
	host, e := wikispaces.DomainHost(u.Host)
	if e != nil {
		return nil
	}
	return &url.URL{Scheme: "https", Host: host}
}
func domainCookie(w http.ResponseWriter, name, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: age})
}
func (s *Server) registerWikiDomainRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /_wiki/session", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, map[string]bool{"enabled": false})
	})
	mux.HandleFunc("POST /api/v1/wiki-domains/authorize", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		central := s.domainOrigin()
		if central == nil || wikiRequestHost(r) != central.Host || !s.isRequestHTTPS(r) || r.Header.Get("Origin") != central.String() || s.deps.WikiSpaces == nil || s.identitySvc == nil {
			spaceErr(w, wikispaces.ErrForbidden)
			return
		}
		p, e := s.identitySvc.VerifyAccessSession(r.Context(), wikiCookie(r, cookieNameHTTPS))
		if e != nil || p == nil || p.CSRFToken == "" ||
			subtle.ConstantTimeCompare([]byte(p.CSRFToken), []byte(r.Header.Get("X-CSRF-Token"))) != 1 {
			spaceErr(w, wikispaces.ErrForbidden)
			return
		}
		var in struct {
			Host      string `json:"host"`
			Challenge string `json:"challenge"`
		}
		if !spaceBody(w, r, &in) {
			return
		}
		d, e := s.deps.WikiSpaces.DomainByHost(r.Context(), in.Host)
		if e != nil {
			spaceErr(w, e)
			return
		}
		if p.TenantID != d.TenantID {
			allowed, err := s.deps.WikiSpaces.CanSelectDomainTenant(r.Context(), d, p.SessionID, in.Challenge)
			if err != nil {
				spaceErr(w, err)
				return
			}
			if !allowed {
				spaceErr(w, wikispaces.ErrForbidden)
				return
			}
			writeV1Error(w, http.StatusConflict, "WIKI_TENANT_SELECTION_REQUIRED", "请先切换到此 Wiki 所属租户",
				map[string]string{"tenant_id": d.TenantID})
			return
		}
		code, e := s.deps.WikiSpaces.IssueDomainTicket(r.Context(), d, p.SessionID, in.Challenge)
		if e != nil {
			spaceErr(w, e)
			return
		}
		writeV1OK(w, 200, map[string]string{"location": "https://" + d.Host + "/_wiki/receive#" + code}, "")
	})
	base := spaceBase + "/{space}/domain"
	for _, verb := range []string{"GET", "PUT", "POST", "DELETE"} {
		mux.HandleFunc(verb+" "+base, func(w http.ResponseWriter, r *http.Request) {
			central := s.domainOrigin()
			u, ok := UserFromContext(r.Context())
			tc, e := tenant.RequireContext(r.Context())
			if !ok || e != nil || u.CSRFToken == "" || u.UserID != tc.ActorID || s.deps.WikiSpaces == nil {
				spaceErr(w, wikispaces.ErrForbidden)
				return
			}
			if central == nil {
				if verb == "GET" {
					writeV1OK(w, 200, map[string]bool{"available": false}, "")
				} else {
					spaceErr(w, wikispaces.ErrForbidden)
				}
				return
			}
			if wikiRequestHost(r) != central.Host || !s.isRequestHTTPS(r) {
				spaceErr(w, wikispaces.ErrForbidden)
				return
			}
			cid, id := r.PathValue("community_id"), r.PathValue("space")
			switch verb {
			case "PUT":
				var in struct {
					Host string `json:"host"`
				}
				if !spaceBody(w, r, &in) {
					return
				}
				e = s.deps.WikiSpaces.RequestDomain(r.Context(), cid, id, in.Host, central.Host)
			case "POST":
				lookup := s.deps.WikiDomainLookup
				if lookup == nil {
					lookup = net.DefaultResolver.LookupTXT
				}
				e = s.deps.WikiSpaces.VerifyDomain(r.Context(), cid, id, lookup)
			case "DELETE":
				e = s.deps.WikiSpaces.RemoveDomain(r.Context(), cid, id)
			}
			if e != nil {
				spaceErr(w, e)
				return
			}
			setup, e := s.deps.WikiSpaces.DomainSettings(r.Context(), cid, id)
			spaceResult(w, 200, struct {
				Available bool `json:"available"`
				wikispaces.DomainSettings
			}{true, setup}, e)
		})
	}
}

var domainAsset = regexp.MustCompile(`^/assets/[A-Za-z0-9_.-]+$`)

func (s *Server) wikiDomainMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := s.domainOrigin()
		if origin != nil && wikiRequestHost(r) == origin.Host {
			next.ServeHTTP(w, r)
			return
		}
		// Original loopback health checks and administrative CLI probes retain the existing listener.
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host == "localhost" || net.ParseIP(host).IsLoopback() {
			next.ServeHTTP(w, r)
			return
		}
		if origin == nil {
			if s.deployMode() != deployModeSaaS || s.deps.WikiSpaces == nil {
				next.ServeHTTP(w, r)
				return
			}
			if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
				(r.URL.Path == "/api/health/live" || r.URL.Path == "/metrics") {
				// Keep process diagnostics available when SQL is down.
				// The metrics endpoint still authenticates its own bearer.
				next.ServeHTTP(w, r)
				return
			}
			// Turning off Wiki domain login must not turn a reserved Wiki
			// hostname into another origin for the console.
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			registered, err := s.deps.WikiSpaces.DomainRegistered(ctx, host)
			cancel()
			if err != nil {
				w.Header().Set("Cache-Control", "no-store")
				writeV1Error(w, http.StatusServiceUnavailable, "WIKI_DOMAIN_LOOKUP_UNAVAILABLE", "暂时无法核对 Wiki 域名", nil)
				return
			}
			if registered {
				w.Header().Set("Cache-Control", "no-store")
				http.NotFound(w, r)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		if s.deps.WikiSpaces == nil || !s.isRequestHTTPS(r) || r.URL.RawPath != "" {
			http.NotFound(w, r)
			return
		}
		d, e := s.deps.WikiSpaces.DomainByHost(r.Context(), wikiRequestHost(r))
		if e != nil {
			http.NotFound(w, r)
			return
		}
		path := r.URL.Path
		read := r.Method == "GET" || r.Method == "HEAD"
		switch {
		case path == "/_wiki/session" && read:
			_, e := s.deps.WikiSpaces.DomainReader(r.Context(), d, wikiCookie(r, domainReaderCookie))
			writeJSON(w, 200, map[string]any{"enabled": true, "authenticated": e == nil, "slug": d.Slug})
			return
		case path == "/_wiki/start" && r.Method == "POST" && r.Header.Get("Origin") == "https://"+d.Host:
			var b [32]byte
			rand.Read(b[:])
			hash := sha256.Sum256(b[:])
			q := url.Values{"host": {d.Host}, "challenge": {hex.EncodeToString(hash[:])}}
			domainCookie(w, domainVerifierCookie, hex.EncodeToString(b[:]), 600)
			writeJSON(w, 200, map[string]string{"location": origin.String() + "/w-auth?" + q.Encode()})
			return
		case path == "/_wiki/exchange" && r.Method == "POST" && r.Header.Get("Origin") == "https://"+d.Host:
			var in struct {
				Code string `json:"code"`
			}
			if !spaceBody(w, r, &in) {
				return
			}
			token, e := s.deps.WikiSpaces.ExchangeDomainTicket(r.Context(), d, in.Code, wikiCookie(r, domainVerifierCookie))
			if e != nil {
				spaceErr(w, wikispaces.ErrForbidden)
				return
			}
			domainCookie(w, domainVerifierCookie, "", -1)
			domainCookie(w, domainReaderCookie, token, 3600)
			writeJSON(w, 200, map[string]string{"location": "/w/" + d.Slug})
			return
		case path == "/_wiki/logout" && r.Method == "POST" && r.Header.Get("Origin") == "https://"+d.Host:
			if e := s.deps.WikiSpaces.RevokeDomainSession(r.Context(), d, wikiCookie(r, domainReaderCookie)); e != nil {
				spaceErr(w, e)
				return
			}
			domainCookie(w, domainReaderCookie, "", -1)
			w.WriteHeader(204)
			return
		case path == "/" && read:
			http.Redirect(w, r, "/w/"+d.Slug, 302)
			return
		case read && (path == "/favicon.svg" || domainAsset.MatchString(path) || path == "/_wiki/receive" || path == "/w/"+d.Slug || strings.HasPrefix(path, "/w/"+d.Slug+"/pages/") && wikiSpaceSlug.MatchString(strings.TrimPrefix(path, "/w/"+d.Slug+"/pages/"))):
			s.serveStatic(w, r)
			return
		case read && isPublicWikiSpacePath(path) && (path == "/api/public/w/"+d.Slug || strings.HasPrefix(path, "/api/public/w/"+d.Slug+"/")):
			if from := r.Header.Get("Origin"); from != "" && from != "https://"+d.Host {
				http.NotFound(w, r)
				return
			}
			if token := wikiCookie(r, domainReaderCookie); token != "" {
				tc, e := s.deps.WikiSpaces.DomainReader(r.Context(), d, token)
				if e == nil {
					ctx := context.WithValue(tenant.WithContext(r.Context(), tc), domainReaderKey{}, d)
					r = r.WithContext(ctx)
				} else if !errors.Is(e, wikispaces.ErrForbidden) {
					spaceErr(w, e)
					return
				}
			}
			// The reader only accepts the verified domain reader context. Never forward platform credentials.
			r = r.Clone(r.Context())
			r.Header.Del("Cookie")
			r.Header.Del("Authorization")
			next.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
}
