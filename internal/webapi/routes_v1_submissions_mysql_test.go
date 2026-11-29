// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/submission"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLSubmissionReviewHTTPAndTelegram(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	manager := &db.Manager{DB: raw}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(manager.InitMainDatabase(ctx))
	pdb := manager.PlatformDB()
	repo := tenantstore.NewRepository(pdb)
	identities := identity.NewService(pdb, database.DialectMySQL)
	a, community, err := repo.CreateTenant(ctx, "submissions-a", "A", "en-US", "UTC")
	must(err)
	b, foreignCommunity, err := repo.CreateTenant(ctx, "submissions-b", "B", "en-US", "UTC")
	must(err)
	actor := func(tid, cid, role, communityRole string) *identity.SessionTokens {
		uid := database.NewUUIDv7Hex()
		_, err := raw.ExecContext(ctx, `INSERT INTO platform_users(id,username,display_name,status) VALUES(?,?,?,'active')`, uid, uid, uid)
		must(err)
		_, err = raw.ExecContext(ctx, `INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')`, tid, uid, role)
		must(err)
		if communityRole != "" {
			_, err = raw.ExecContext(ctx, `INSERT INTO team_community_grants(tenant_id,community_id,user_id,role) VALUES(?,?,?,?)`, tid, cid, uid, communityRole)
			must(err)
		}
		tokens, err := identities.IssueSessionForPrincipal(ctx, identity.Principal{UserID: uid, TenantID: tid, Roles: []string{role}}, "", "")
		must(err)
		return tokens
	}
	reviewer := actor(a.ID, community.ID, tenant.RoleCommunityMember, tenant.RoleModerator)
	analyst := actor(a.ID, community.ID, tenant.RoleCommunityMember, tenant.RoleAnalyst)
	foreign := actor(b.ID, foreignCommunity.ID, tenant.RoleTenantOwner, "")
	legacyOwner := actor(tenant.DefaultTenantID, tenant.DefaultCommunityID, tenant.RoleTenantOwner, "")
	const chat = int64(-1001234567890)
	const noReceiptChat = chat - 1
	const legacyChat = chat - 2
	for _, bind := range []struct {
		tid string
		cid string
		id  int64
	}{
		{a.ID, community.ID, chat}, {a.ID, community.ID, noReceiptChat},
		{tenant.DefaultTenantID, tenant.DefaultCommunityID, legacyChat},
	} {
		_, err = repo.BindManagedChat(tenant.WithContext(ctx, tenant.Context{TenantID: bind.tid}), bind.cid, bind.id, tenant.ChatTypeChannel, "Destination", "")
		must(err)
	}
	insert := func(tid, cid string, target int64, title string, media any) int64 {
		res, err := raw.ExecContext(ctx, `INSERT INTO submissions (tenant_id,community_id,submitter_id,submitter_name,title,content,status,target_channel,media_files)
			VALUES(?,?,404,'fixture_author',?,'正文 ||保密||','pending',?,?)`, tid, cid, title, fmt.Sprint(target), media)
		must(err)
		id, err := res.LastInsertId()
		must(err)
		return id
	}
	const jpeg = `[{"file_data":"/9j/4AAQ","file_name":"fixture.jpg","type":"photo","mime_type":"image/jpeg"}]`
	itemID := insert(a.ID, community.ID, chat, "a submission", jpeg)
	privateID := insert(b.ID, foreignCommunity.ID, chat, "foreign contents", jpeg)
	missingID := insert(a.ID, community.ID, noReceiptChat, "no receipt", nil)
	foreignTargetID := insert(a.ID, community.ID, legacyChat, "foreign destination", nil)
	legacyID := insert(tenant.DefaultTenantID, tenant.DefaultCommunityID, legacyChat, "legacy callback", nil)

	var photos, texts atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChatMember"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"status":"administrator","user":{"id":123,"is_bot":true,"first_name":"Bot"},"can_post_messages":true}}`))
		case strings.HasSuffix(r.URL.Path, "/sendPhoto"):
			photos.Add(1)
			if err := r.ParseMultipartForm(1 << 20); err != nil || r.FormValue("chat_id") != fmt.Sprint(chat) ||
				!strings.Contains(r.FormValue("caption_entities"), `"type":"spoiler"`) || !strings.Contains(r.FormValue("caption"), "保密") {
				t.Errorf("unexpected photo publication: %v", err)
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":99}}`))
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			texts.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"type":"channel","title":"Destination","username":"public_target"}}`, chat)
		default:
			w.WriteHeader(404)
		}
	}))
	defer provider.Close()
	cfg := newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nTELEGRAM_BOT_TOKEN=123:fixture\n")
	runtime, err := botingress.NewNativeMain(cfg, pdb, database.DialectMySQL, tg.NewDirectBotAPI(tg.WithDirectBaseURL(provider.URL)), webTestLogger())
	must(err)
	reviews := submission.NewReviewService(submission.ReviewDeps{Repo: manager, ReviewedSender: runtime, Logger: webTestLogger()})
	server := New(Deps{Config: cfg, DB: manager, ControlPlane: true, TenantRepo: repo, Identity: identities,
		SubmissionReviews: reviews, CheckDistributionTarget: runtime.CheckDistributionTarget, Logger: webTestLogger()})
	url := func(cid string) string { return "https://console.test/api/v1/communities/" + cid + "/submissions" }
	reviewPath := func(cid string, id int64) string { return fmt.Sprintf("%s/%d/review", url(cid), id) }
	call := func(tokens *identity.SessionTokens, method, endpoint, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, endpoint, bytes.NewBufferString(body))
		r.Header.Set("Origin", "https://console.test")
		r.Header.Set("Content-Type", "application/json")
		if tokens != nil {
			r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: tokens.AccessToken})
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		return w
	}
	expect := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("expected %d, got %d: %s", status, w.Code, w.Body.String())
		}
	}
	expect(call(nil, "GET", url(community.ID), ""), 401)
	expect(call(analyst, "GET", url(community.ID), ""), 403)
	expect(call(foreign, "GET", url(community.ID), ""), 403)
	list := call(reviewer, "GET", url(community.ID), "")
	expect(list, 200)
	if strings.Contains(list.Body.String(), "foreign contents") || strings.Contains(list.Body.String(), "/9j/4AAQ") {
		t.Fatal("queue exposed an attachment or another tenant")
	}
	expect(call(reviewer, "GET", fmt.Sprintf("%s/%d/media/0", url(community.ID), privateID), ""), 404)
	attachment := call(reviewer, "GET", fmt.Sprintf("%s/%d/media/0", url(community.ID), itemID), "")
	expect(attachment, 200)
	if attachment.Header().Get("Content-Type") != "image/jpeg" || !strings.Contains(attachment.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatal("attachment preview was not constrained")
	}
	const approve = `{"decision":"approve","revision":1}`
	expect(call(reviewer, "POST", reviewPath(community.ID, foreignTargetID), approve), 409)
	var parallel [2]*httptest.ResponseRecorder
	var requests sync.WaitGroup
	for i := range parallel {
		requests.Go(func() { parallel[i] = call(reviewer, "POST", reviewPath(community.ID, itemID), approve) })
	}
	requests.Wait()
	var succeeded, conflicts int
	for _, response := range parallel {
		switch response.Code {
		case 200:
			succeeded++
			if !strings.Contains(response.Body.String(), `"status":"published"`) {
				t.Fatalf("valid receipt was not recorded: %s", response.Body.String())
			}
		case 409:
			conflicts++
		}
	}
	if succeeded != 1 || conflicts != 1 || photos.Load() != 1 {
		t.Fatalf("approval did not claim exactly one publish: %d %d photos=%d", parallel[0].Code, parallel[1].Code, photos.Load())
	}
	unknown := call(reviewer, "POST", reviewPath(community.ID, missingID), approve)
	expect(unknown, 200)
	var response struct{ Data db.SubmissionReviewItem }
	must(json.Unmarshal(unknown.Body.Bytes(), &response))
	if response.Data.Status != "approved" || texts.Load() != 1 {
		t.Fatal("missing Telegram receipt was treated as success")
	}
	expect(call(reviewer, "POST", reviewPath(community.ID, missingID), approve), 409)
	if _, err := manager.ApproveSubmission(ctx, legacyID, 1234, false); err != nil {
		t.Fatal(err)
	}
	expect(call(legacyOwner, "POST", reviewPath(tenant.DefaultCommunityID, legacyID), approve), 409)
	if err := manager.RejectSubmission(ctx, legacyID, 1234); !errors.Is(err, db.ErrSubmissionConflict) {
		t.Fatalf("legacy callback changed an approved submission: %v", err)
	}
}

func TestMySQLSubmissionReviewMigrationPreservesLegacyReview(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	if _, err := raw.ExecContext(ctx, `CREATE TABLE submissions (
		id BIGINT PRIMARY KEY, tenant_id CHAR(32), community_id CHAR(32),
		status VARCHAR(32), reviewed_by BIGINT, created_at DATETIME)`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO submissions VALUES (42,?,?,'approved',819,UTC_TIMESTAMP())`, tenant.DefaultTenantID, tenant.DefaultCommunityID); err != nil {
		t.Fatal(err)
	}
	var reviewMigration database.Migration
	for _, migration := range tenantstore.P0Migrations() {
		if migration.Version == 68 {
			reviewMigration = migration
			break
		}
	}
	runner, err := database.NewMigrationRunner(reviewMigration)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err = runner.Apply(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}
	var status string
	var reviewer, revision int64
	var webReviewer *string
	err = raw.QueryRowContext(ctx, `SELECT status,reviewed_by,review_revision,reviewed_by_platform_id FROM submissions WHERE id=42`).Scan(&status, &reviewer, &revision, &webReviewer)
	if err != nil || status != "approved" || reviewer != 819 || revision != 1 || webReviewer != nil {
		t.Fatalf("legacy review evidence changed: status=%q reviewer=%d revision=%d web=%v error=%v", status, reviewer, revision, webReviewer, err)
	}
}
