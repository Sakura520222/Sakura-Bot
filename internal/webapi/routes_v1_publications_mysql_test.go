// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/publishing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLScheduledPublicationsHTTPAndWorker(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := raw.ExecContext(ctx, query, args...)
		must(err)
	}
	migrate, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(err)
	migrate.LockName = "scheduled-publications-" + database.NewUUIDv7Hex()
	_, err = migrate.Apply(ctx, raw)
	must(err)
	pdb := database.NewPlatformDB(raw)
	repo := tenantstore.NewRepository(pdb)
	ident := identity.NewService(pdb, database.DialectMySQL)
	a, community, err := repo.CreateTenant(ctx, "posting-a", "A", "en-US", "UTC")
	must(err)
	b, otherCommunity, err := repo.CreateTenant(ctx, "posting-b", "B", "en-US", "UTC")
	must(err)
	actor := func(tid, role string) *identity.SessionTokens {
		t.Helper()
		id := database.NewUUIDv7Hex()
		exec(`INSERT INTO platform_users(id,username,display_name,status) VALUES(?,?,?,'active')`, id, id, id)
		exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')`, tid, id, role)
		tokens, err := ident.IssueSessionForPrincipal(ctx, identity.Principal{UserID: id, TenantID: tid, Roles: []string{role}}, "", "")
		must(err)
		return tokens
	}
	owner := actor(a.ID, tenant.RoleTenantOwner)
	operator := actor(a.ID, tenant.RoleCommunityMember)
	analyst := actor(a.ID, tenant.RoleCommunityMember)
	foreign := actor(b.ID, tenant.RoleTenantOwner)
	for _, grant := range []struct{ id, role string }{
		{operator.Principal.UserID, tenant.RoleOperator}, {analyst.Principal.UserID, tenant.RoleAnalyst},
	} {
		exec(`INSERT INTO team_community_grants(tenant_id,user_id,community_id,role) VALUES(?,?,?,?)`, a.ID, grant.id, community.ID, grant.role)
	}
	inA := tenant.WithContext(ctx, tenant.Context{TenantID: a.ID, ActorID: owner.Principal.UserID})
	inB := tenant.WithContext(ctx, tenant.Context{TenantID: b.ID, ActorID: foreign.Principal.UserID})
	const chat = int64(-1001234567890)
	channel, err := repo.BindManagedChat(inA, community.ID, chat, tenant.ChatTypeChannel, "A announcements", "a_posts")
	must(err)
	foreignChannel, err := repo.BindManagedChat(inB, otherCommunity.ID, chat-1, tenant.ChatTypeChannel, "B", "b_posts")
	must(err)

	type packet struct {
		Chat     int64                  `json:"chat_id"`
		Text     string                 `json:"text"`
		Entities []models.MessageEntity `json:"entities"`
	}
	var sent atomic.Int32
	var expireWhileChecking atomic.Pointer[string]
	telegramMessages := make(chan packet, 8)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChatMember"):
			if id := expireWhileChecking.Load(); id != nil {
				_, err := raw.ExecContext(r.Context(), `UPDATE scheduled_publications SET lease_until=1
					WHERE tenant_id=? AND id=? AND state='sending'`, a.ID, *id)
				if err != nil {
					t.Error(err)
				}
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"status":"administrator","user":{"id":123,"is_bot":true,"first_name":"Bot"},"can_post_messages":true}}`))
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var msg packet
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				w.WriteHeader(400)
				return
			}
			sent.Add(1)
			telegramMessages <- msg
			if msg.Text == "受理回执丢失" {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":99}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer provider.Close()
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nTELEGRAM_BOT_TOKEN=123:fixture\n")
	api := tg.NewDirectBotAPI(tg.WithDirectBaseURL(provider.URL))
	runtime, err := botingress.NewNativeMain(cfg, pdb, database.DialectMySQL, api, webTestLogger())
	must(err)
	another, err := botingress.NewNativeMain(cfg, pdb, database.DialectMySQL, api, webTestLogger())
	must(err)
	server := New(Deps{Config: cfg, ControlPlane: true, TenantRepo: repo, Identity: ident, Publications: runtime.Publications(),
		CheckDistributionTarget: runtime.CheckDistributionTarget, Logger: webTestLogger()})
	url := "https://console.test/api/v1/communities/" + community.ID + "/publications"
	call := func(tokens *identity.SessionTokens, method, endpoint string, body any, want int, out any) {
		t.Helper()
		payload, err := json.Marshal(body)
		must(err)
		r := httptest.NewRequest(method, endpoint, bytes.NewReader(payload))
		r.Header.Set("Origin", "https://console.test")
		r.Header.Set("Content-Type", "application/json")
		if tokens != nil {
			r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: tokens.AccessToken})
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got %d, want %d: %s", method, endpoint, w.Code, want, w.Body.String())
		}
		if out != nil {
			must(json.Unmarshal(w.Body.Bytes(), &struct{ Data any }{Data: out}))
		}
	}
	create := func(tokens *identity.SessionTokens, source, key string) publishing.Publication {
		t.Helper()
		var result publishing.Publication
		call(tokens, "POST", url, map[string]any{
			"asset_id": channel.ID, "publish_at": time.Now().Add(time.Minute).Truncate(time.Second).UnixMilli(),
			"markdown": source, "client_key": key,
		}, 201, &result)
		return result
	}
	call(nil, "GET", url, nil, 401, nil)
	call(foreign, "GET", url, nil, 403, nil)
	call(analyst, "GET", url, nil, 403, nil)
	call(operator, "POST", url, map[string]any{
		"asset_id": foreignChannel.ID, "publish_at": time.Now().Add(time.Minute).UnixMilli(), "markdown": "wrong channel", "client_key": database.NewUUIDv7Hex(),
	}, 404, nil)
	var preview publishing.Message
	call(operator, "POST", url+"/preview", map[string]string{"markdown": "**验收🌸**"}, 200, &preview)
	if preview.Text != "验收🌸" || len(preview.Entities) != 1 || preview.Entities[0].Length != 4 {
		t.Fatalf("incorrect preview: %+v", preview)
	}
	key := database.NewUUIDv7Hex()
	original := create(operator, "取消的内容", key)
	var retry publishing.Publication
	call(operator, "POST", url, map[string]any{
		"asset_id": channel.ID, "publish_at": original.PublishAt, "markdown": original.Markdown, "client_key": key,
	}, 201, &retry)
	if original.ID != retry.ID {
		t.Fatal("idempotency key duplicated a schedule")
	}
	var edited publishing.Publication
	call(operator, "PUT", url+"/"+original.ID, map[string]any{
		"asset_id": channel.ID, "publish_at": original.PublishAt, "markdown": "修改的内容", "revision": original.Revision,
	}, 200, &edited)
	call(operator, "POST", url+"/"+original.ID+"/cancel", map[string]int64{"revision": original.Revision}, 409, nil)
	call(operator, "POST", url+"/"+edited.ID+"/cancel", map[string]int64{"revision": edited.Revision}, 200, nil)

	accepted := create(owner, "**实际格式🌸**", database.NewUUIDv7Hex())
	rejected := create(operator, "撤销权限后不得发出", database.NewUUIDv7Hex())
	ambiguous := create(owner, "受理回执丢失", database.NewUUIDv7Hex())
	expired := create(owner, "失去进程的投递", database.NewUUIDv7Hex())
	expiredBeforeSend := create(owner, "发件前租约已经失效", database.NewUUIDv7Hex())
	expireWhileChecking.Store(&expiredBeforeSend.ID)
	exec(`DELETE FROM team_community_grants WHERE tenant_id=? AND user_id=? AND community_id=?`, a.ID, operator.Principal.UserID, community.ID)
	exec(`UPDATE scheduled_publications SET publish_at=1,next_attempt=1 WHERE tenant_id=? AND id IN (?,?,?,?)`,
		a.ID, accepted.ID, rejected.ID, ambiguous.ID, expiredBeforeSend.ID)
	exec(`UPDATE scheduled_publications SET state='sending',lease_until=1 WHERE tenant_id=? AND id=?`,
		a.ID, expired.ID)
	workers, stop := context.WithCancel(ctx)
	done := make(chan error, 2)
	go func() { done <- runtime.RunPublications(workers) }()
	go func() { done <- another.RunPublications(workers) }()
	t.Cleanup(func() {
		stop()
		must(<-done)
		must(<-done)
	})
	want := map[string]string{
		accepted.ID: "published", rejected.ID: "failed", ambiguous.ID: "unknown",
		expired.ID: "unknown", expiredBeforeSend.ID: "unknown",
	}
	poll, cancel := context.WithTimeout(ctx, 14*time.Second)
	defer cancel()
	for len(want) > 0 {
		select {
		case <-poll.Done():
			t.Fatalf("delivery did not terminate: %v", want)
		default:
		}
		var res publishing.Page
		call(owner, "GET", url, nil, 200, &res)
		for _, job := range res.Items {
			if want[job.ID] == job.State {
				delete(want, job.ID)
			}
		}
		time.Sleep(75 * time.Millisecond)
	}
	if sent.Load() != 2 {
		t.Fatalf("expected one accepted and one ambiguous Telegram request, got %d", sent.Load())
	}
	close(telegramMessages)
	found := false
	for msg := range telegramMessages {
		if msg.Text == "实际格式🌸" && msg.Chat == chat && len(msg.Entities) == 1 && msg.Entities[0].Length == 6 {
			found = true
		}
	}
	if !found {
		t.Fatal("the stored rich text was not delivered")
	}
}
