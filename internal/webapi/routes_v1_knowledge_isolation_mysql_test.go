// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appdb "github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestMySQLPrivateArchiveHTTPIsolation(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = "archive-http-" + database.NewUUIDv7Hex()
	if _, err := runner.Apply(ctx, raw); err != nil {
		t.Fatal(err)
	}
	manager := &appdb.Manager{DB: raw}
	platform := manager.PlatformDB()
	ident := identity.NewService(platform, database.DialectMySQL)
	repo := tenantstore.NewRepository(platform)
	archive := knowledgearchive.NewStore(platform.Scoped(), database.DialectMySQL)
	s := New(Deps{DB: manager, Identity: ident, TenantRepo: repo, KnowledgeArchive: archive, ControlPlane: true,
		Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nQDRANT_URL=\n"), Logger: webTestLogger()})
	t.Cleanup(s.ClosePrivateKnowledge)

	type fixture struct {
		session *identity.SessionTokens
		chat    *tenant.ManagedChat
		text    string
	}
	seed := func(name string, chatID int64) fixture {
		t.Helper()
		code := "ARCHIVE-" + name
		if _, err := ident.CreateInviteCode(ctx, "", code, 1, time.Hour); err != nil {
			t.Fatal(err)
		}
		session, err := ident.RegisterWithInvite(ctx, code, name, name, "ArchiveFixturePassword!2026", name, "en-US", "", "")
		if err != nil {
			t.Fatal(err)
		}
		p := session.Principal
		scoped := tenant.WithContext(ctx, tenant.Context{TenantID: p.TenantID, ActorID: p.UserID, Roles: p.Roles})
		community, err := repo.DefaultCommunityID(scoped)
		if err != nil {
			t.Fatal(err)
		}
		chat, err := repo.BindManagedChat(scoped, community, chatID, tenant.ChatTypeChannel, name, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := archive.SetEnabled(scoped, *chat, true); err != nil {
			t.Fatal(err)
		}
		text := "private archive fixture for " + name
		published := time.Now().Add(time.Second).Unix()
		// Both channels reuse the same native message IDs and archive revision.
		if err := archive.Apply(scoped, *chat, 1, []knowledgearchive.Mutation{
			{MessageID: 42, PublishedAt: published, Text: text + " first"},
			{MessageID: 43, PublishedAt: published, Text: text + " second"},
		}); err != nil {
			t.Fatal(err)
		}
		return fixture{session: session, chat: chat, text: text}
	}
	a := seed("archivealpha", -1001111111081)
	b := seed("archivebeta", -1001111111082)
	if a.chat.TenantID == b.chat.TenantID || a.chat.CommunityID == b.chat.CommunityID || a.session.AccessToken == b.session.AccessToken {
		t.Fatal("archive fixtures must use independent tenant sessions and communities")
	}

	path := func(community, asset string) string {
		return "/api/v1/communities/" + community + "/managed-chats/" + asset + "/knowledge"
	}
	type envelope struct {
		Code string          `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	request := func(who fixture, method, url, body string, want int) envelope {
		t.Helper()
		const origin = "https://console.example.test"
		req := httptest.NewRequestWithContext(ctx, method, origin+url, strings.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-ID", who.session.Principal.TenantID)
		req.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: who.session.AccessToken})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		var response envelope
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != want {
			t.Fatalf("%s %s got %d %s, want %d: %v", method, url, w.Code, w.Body, want, err)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("private archive response can be cached")
		}
		return response
	}
	page := func(who fixture, url string) knowledgearchive.Page {
		t.Helper()
		var result knowledgearchive.Page
		if err := json.Unmarshal(request(who, http.MethodGet, url, "", 200).Data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	for _, pair := range []struct{ own, foreign fixture }{{a, b}, {b, a}} {
		own, foreign := pair.own, pair.foreign
		ownPath := path(own.chat.CommunityID, own.chat.ID)
		var state knowledgearchive.State
		if err := json.Unmarshal(request(own, http.MethodGet, ownPath+"/archive", "", 200).Data, &state); err != nil || !state.Enabled || state.Revision != 1 {
			t.Fatalf("the authorized archive detail was not returned: %+v %v", state, err)
		}
		first := page(own, ownPath+"/sources?limit=1")
		if len(first.Items) != 1 || first.Items[0].MessageID != 42 || first.Items[0].Text != own.text+" first" || !first.HasMore || first.Next.MessageID != 42 || first.Next.Revision != 1 {
			t.Fatalf("wrong first page for the authenticated tenant: %+v", first)
		}
		cursor := fmt.Sprintf("?after_revision=%d&after_message_id=%d", first.Next.Revision, first.Next.MessageID)
		last := page(own, ownPath+"/sources"+cursor)
		if len(last.Items) != 1 || last.Items[0].MessageID != 43 || last.Items[0].Text != own.text+" second" || last.HasMore {
			t.Fatalf("wrong next page for the authenticated tenant: %+v", last)
		}

		// Check the actual foreign IDs and mismatched community/asset pairs.
		foreignPath := path(foreign.chat.CommunityID, foreign.chat.ID)
		for _, route := range []struct{ method, url, body string }{
			{http.MethodGet, foreignPath + "/archive", ""},
			{http.MethodGet, foreignPath + "/sources", ""},
			{http.MethodGet, foreignPath + "/sources" + cursor, ""},
			{http.MethodGet, path(own.chat.CommunityID, foreign.chat.ID) + "/sources", ""},
			{http.MethodGet, path(foreign.chat.CommunityID, own.chat.ID) + "/archive", ""},
			{http.MethodPost, foreignPath + "/archive/search", `{"query":"private archive fixture"}`},
		} {
			response := request(own, route.method, route.url, route.body, 404)
			if response.Code != "MANAGED_CHAT_NOT_FOUND" || len(response.Data) != 0 {
				t.Fatalf("foreign route %s returned content or the wrong gate: %+v", route.url, response)
			}
		}
	}
}
