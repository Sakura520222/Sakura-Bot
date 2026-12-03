// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

type takeoverVerifierFunc func(context.Context, int64, int64) (tenantstore.VerifiedChat, error)

func (f takeoverVerifierFunc) VerifyChat(ctx context.Context, chat, user int64) (tenantstore.VerifiedChat, error) {
	return f(ctx, chat, user)
}

func TestMySQLManagedChatCreatorTakeover(t *testing.T) {
	raw := isolatedMySQLWikiStore(t).DB
	m := &db.Manager{DB: raw}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(m.InitMainDatabase(ctx))
	must(m.EnsureAuditSchema(ctx))
	exec := func(stmt string, args ...any) {
		t.Helper()
		_, err := raw.ExecContext(ctx, stmt, args...)
		must(err)
	}
	repo := tenantstore.NewRepository(m.PlatformDB())
	onboarding := tenantstore.NewOnboardingService(repo)
	newActor := func(slug string) (context.Context, tenant.Context) {
		t.Helper()
		workspace, community, err := repo.CreateTenant(ctx, slug, slug, "en-US", "UTC")
		must(err)
		actor := tenant.Context{TenantID: workspace.ID, CommunityID: community.ID, ActorID: database.NewUUIDv7Hex()}
		exec(`INSERT INTO platform_users(id,username,display_name) VALUES(?,?,?)`, actor.ActorID, actor.ActorID, slug)
		exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')`, actor.TenantID, actor.ActorID)
		return tenant.WithContext(ctx, actor), actor
	}
	sourceCtx, source := newActor("takeover-source")
	targetCtx, target := newActor("takeover-target")
	const botID, applicant, chatID = 123456, 4242, -1002000000121
	asset, err := repo.BindManagedChat(sourceCtx, source.CommunityID, chatID, tenant.ChatTypeSupergroup, "Private old title", "")
	must(err)
	prepare := func(scope context.Context, community string) string {
		t.Helper()
		challenge, err := onboarding.CreateBindChallenge(scope, community, botID, "SampleBot")
		must(err)
		picker, err := onboarding.OpenPicker(ctx, botID, applicant, challenge.Token)
		must(err)
		selected, err := onboarding.RecordChatSelection(ctx, botID, applicant, picker.RequestID, chatID)
		must(err)
		if !selected {
			t.Fatal("selection was not recorded")
		}
		return challenge.Token
	}
	token := prepare(targetCtx, target.CommunityID)
	creator := false
	verifies := 0
	verify := takeoverVerifierFunc(func(_ context.Context, chat, user int64) (tenantstore.VerifiedChat, error) {
		verifies++
		if chat != chatID || user != applicant {
			t.Fatalf("live verification escaped the bound receipt: %d, %d", chat, user)
		}
		return tenantstore.VerifiedChat{Type: tenant.ChatTypeSupergroup, Title: "Live Telegram title", Creator: creator}, nil
	})
	request := func() (tenantstore.ChatTakeover, error) {
		return onboarding.RequestChatTakeover(targetCtx, target.CommunityID, token, botID, verify)
	}
	if _, err := request(); !errors.Is(err, tenantstore.ErrChatTakeoverIdentity) || verifies != 0 {
		t.Fatalf("unlinked identity was used: %v, Telegram calls=%d", err, verifies)
	}
	exec(`INSERT INTO user_identities(id,user_id,provider,subject,created_at,updated_at)
		VALUES(?,?,?,'4242',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, database.NewUUIDv7Hex(), target.ActorID, identity.ProviderTelegramOIDC)
	if _, err := request(); !errors.Is(err, tenantstore.ErrChatCreatorRequired) {
		t.Fatalf("ordinary administrator initiated a takeover: %v", err)
	}
	creator = true
	exec(`CREATE TRIGGER reject_incoming_takeover_audit BEFORE INSERT ON audit_events FOR EACH ROW
		BEGIN IF NEW.action='chat.takeover.received' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='audit fixture unavailable'; END IF; END`)
	if _, err := request(); err == nil {
		t.Fatal("takeover committed without the receiving tenant audit")
	}
	exec(`DROP TRIGGER reject_incoming_takeover_audit`)
	auditPage, err := audit.ListTenant(targetCtx, m.PlatformDB(), "")
	must(err)
	requests, err := onboarding.ListChatTakeovers(targetCtx, target.CommunityID)
	must(err)
	if len(auditPage.Items) != 0 || len(requests) != 0 {
		t.Fatal("failed audit write left an outgoing event or request")
	}
	first, err := request()
	must(err)
	again, err := request()
	must(err)
	if first != again || first.Status != "pending" || first.ReviewBy != "source_admin" || first.Title != "Live Telegram title" {
		t.Fatalf("takeover request was not safely recorded and reused: %+v / %+v", first, again)
	}
	owner, err := repo.ResolveChatOwner(ctx, chatID)
	must(err)
	if owner.ID != asset.ID || owner.TenantID != source.TenantID || !owner.Enabled {
		t.Fatalf("a pending request changed the original binding: %+v", owner)
	}
	assertList := func(scope context.Context, actor tenant.Context, direction, status string) {
		t.Helper()
		items, err := onboarding.ListChatTakeovers(scope, actor.CommunityID)
		must(err)
		if len(items) != 1 || items[0].ID != first.ID || items[0].Direction != direction || items[0].Status != status {
			t.Fatalf("unexpected takeover projection: %+v", items)
		}
		payload, err := json.Marshal(items[0])
		must(err)
		for _, private := range []string{source.TenantID, target.TenantID, source.ActorID, target.ActorID, asset.ID, "Private old title"} {
			if strings.Contains(string(payload), private) {
				t.Fatalf("takeover projection included private fields: %s", payload)
			}
		}
	}
	assertList(targetCtx, target, "outgoing", "pending")
	assertList(sourceCtx, source, "incoming", "pending")
	exec(`UPDATE tenant_members SET role='community_member' WHERE tenant_id=? AND user_id=?`, source.TenantID, source.ActorID)
	exec(`INSERT INTO team_community_grants(tenant_id,user_id,community_id,role) VALUES(?,?,?,'community_admin')`,
		source.TenantID, source.ActorID, source.CommunityID)
	items, err := onboarding.ListChatTakeovers(sourceCtx, source.CommunityID)
	must(err)
	if len(items) != 0 {
		t.Fatalf("former tenant admin retained access to incoming notices: %+v", items)
	}
	exec(`UPDATE tenant_members SET role='tenant_owner' WHERE tenant_id=? AND user_id=?`, source.TenantID, source.ActorID)
	exec(`UPDATE chat_bind_challenges SET expires_at=TIMESTAMPADD(SECOND,-1,UTC_TIMESTAMP(6)) WHERE tenant_id=? AND actor_id=?`,
		target.TenantID, target.ActorID)
	if _, err := request(); !errors.Is(err, tenantstore.ErrInvalidBindChallenge) {
		t.Fatalf("expired proof replay succeeded: %v", err)
	}
	var count int
	must(raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM system_audit_logs WHERE target=? AND action IN ('chat.takeover.requested','chat.takeover.received')", first.ID).Scan(&count))
	if count != 2 {
		t.Fatalf("expected one audit record per side, got %d", count)
	}
	assertAudit := func(scope context.Context, id, action, actor string) {
		t.Helper()
		page, err := audit.ListTenant(scope, m.PlatformDB(), "")
		must(err)
		matches := 0
		for _, event := range page.Items {
			if event.Target != id {
				continue
			}
			matches++
			if event.Action != action || event.Actor != actor || !event.Success {
				t.Fatalf("unexpected takeover audit event: %+v", event)
			}
		}
		if matches != 1 {
			t.Fatalf("expected one event for takeover %s, got %+v", id, page.Items)
		}
	}
	assertAudit(targetCtx, first.ID, "chat.takeover.requested", target.ActorID)
	assertAudit(sourceCtx, first.ID, "chat.takeover.received", "system")
	must(repo.RemoveManagedChat(sourceCtx, source.CommunityID, asset.ID))
	assertList(targetCtx, target, "outgoing", "released")
	_, err = repo.BindManagedChat(targetCtx, target.CommunityID, chatID, tenant.ChatTypeSupergroup, "Rebound group", "")
	must(err)
	assertList(targetCtx, target, "outgoing", "bound")

	// Moving between communities of one tenant creates just one audit event
	// for that tenant, although the two community projections are distinct.
	alternate := target
	alternate.CommunityID = database.NewUUIDv7Hex()
	exec(`INSERT INTO communities(id,tenant_id,slug,name) VALUES(?,?,'alternate','Alternate')`, alternate.CommunityID, alternate.TenantID)
	alternateCtx := tenant.WithContext(ctx, alternate)
	crossCommunity, err := onboarding.RequestChatTakeover(alternateCtx, alternate.CommunityID, prepare(alternateCtx, alternate.CommunityID), botID, verify)
	must(err)
	assertAudit(targetCtx, crossCommunity.ID, "chat.takeover.requested", target.ActorID)
}

func TestMySQLTakeoverNoticesDetachAtV72(t *testing.T) {
	raw := isolatedMySQLWikiStore(t).DB
	m := &db.Manager{DB: raw}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(m.InitDatabase(ctx))
	must(m.InitComments(ctx))
	must(m.RunMigrations(ctx))
	var baseline []database.Migration
	var detach database.Migration
	for _, migration := range tenantstore.P0Migrations() {
		if migration.Version <= 71 {
			baseline = append(baseline, migration)
		} else if migration.Version == 72 {
			detach = migration
		}
	}
	if detach.UpFunc == nil {
		t.Fatal("missing V72 takeover notice migration")
	}
	runner, err := database.NewMigrationRunner(baseline...)
	must(err)
	_, err = runner.Apply(ctx, raw)
	must(err)

	exec := func(stmt string, args ...any) {
		t.Helper()
		_, err := raw.ExecContext(ctx, stmt, args...)
		must(err)
	}
	repo := tenantstore.NewRepository(m.PlatformDB())
	newActor := func(slug string) tenant.Context {
		t.Helper()
		workspace, community, err := repo.CreateTenant(ctx, slug, slug, "en-US", "UTC")
		must(err)
		actor := tenant.Context{TenantID: workspace.ID, CommunityID: community.ID, ActorID: database.NewUUIDv7Hex()}
		exec(`INSERT INTO platform_users(id,username,display_name) VALUES(?,?,?)`, actor.ActorID, actor.ActorID, slug)
		exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')`, actor.TenantID, actor.ActorID)
		return actor
	}
	source, requester := newActor("notice-source"), newActor("notice-requester")
	sourceCtx := tenant.WithContext(ctx, source)
	const chatID = -1002000000122
	asset, err := repo.BindManagedChat(sourceCtx, source.CommunityID, chatID, tenant.ChatTypeSupergroup, "Original chat", "")
	must(err)
	writeV71 := func() string {
		t.Helper()
		id := database.NewUUIDv7Hex()
		exec(`INSERT INTO managed_chat_takeover_requests(id,tenant_id,community_id,actor_id,source_asset_id,telegram_chat_id,title,created_at_ms)
			VALUES(?,?,?,?,?,?,'Verified chat',1700000000000)`, id, requester.TenantID, requester.CommunityID, requester.ActorID, asset.ID, chatID)
		exec(`INSERT INTO managed_chat_takeover_notices(request_id,tenant_id,community_id) VALUES(?,?,?)`, id, source.TenantID, source.CommunityID)
		return id
	}
	id := writeV71()
	must(runner.Register(detach))
	_, err = runner.Apply(ctx, raw)
	must(err)
	conn, err := raw.Conn(ctx)
	must(err)
	err = detach.UpFunc(ctx, conn)
	must(errors.Join(err, conn.Close()))
	var localFKs, crossFKs int
	must(raw.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CONSTRAINT_NAME='fk_chat_takeover_notice_request'),0)
		FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA=DATABASE()
		AND TABLE_NAME='managed_chat_takeover_notices'`).Scan(&localFKs, &crossFKs))
	if localFKs != 2 || crossFKs != 0 {
		t.Fatalf("notice must keep both local ownership constraints and no cross-tenant cascade: %d/%d", localFKs, crossFKs)
	}
	exec(`DELETE FROM managed_chat_takeover_requests WHERE tenant_id=?`, requester.TenantID)
	onboarding := tenantstore.NewOnboardingService(repo)
	items, err := onboarding.ListChatTakeovers(sourceCtx, source.CommunityID)
	must(err)
	if len(items) != 1 || items[0].ID != id || items[0].Direction != "incoming" || items[0].Status != "superseded" ||
		items[0].Title != "Verified chat" || items[0].TelegramChatID != "-1002000000122" || items[0].CreatedAt.UnixMilli() != 1700000000000 {
		t.Fatalf("requester erasure changed the source-owned notice: %+v", items)
	}
	owner, err := repo.ResolveChatOwner(ctx, chatID)
	must(err)
	if owner.ID != asset.ID || owner.TenantID != source.TenantID || !owner.Enabled {
		t.Fatalf("requester erasure changed the source binding: %+v", owner)
	}
	legacyWrite := writeV71()
	items, err = onboarding.ListChatTakeovers(sourceCtx, source.CommunityID)
	must(err)
	found := false
	for _, item := range items {
		found = found || item.ID == legacyWrite && item.Title == "Verified chat" && item.Status == "pending"
	}
	if !found {
		t.Fatalf("an older writer's notice is not readable: %+v", items)
	}
	for i := 1; i <= 49; i++ {
		exec(`INSERT INTO managed_chat_takeover_notices(request_id,tenant_id,community_id,telegram_chat_id,title,created_at_ms)
			VALUES(?,?,?,?,'Earlier notice',1700000000000)`, fmt.Sprintf("%032x", i), source.TenantID, source.CommunityID, chatID)
	}
	firstPage, err := onboarding.ListChatTakeoverPage(sourceCtx, source.CommunityID, 1)
	must(err)
	lastPage, err := onboarding.ListChatTakeoverPage(sourceCtx, source.CommunityID, 2)
	must(err)
	if len(firstPage.Items) != 50 || firstPage.NextPage != 2 || len(lastPage.Items) != 1 || lastPage.NextPage != 0 ||
		lastPage.Items[0].ID != fmt.Sprintf("%032x", 1) || lastPage.Items[0].Direction != "incoming" {
		t.Fatalf("pagination lost or reordered earlier notices: first=%d next=%d last=%+v", len(firstPage.Items), firstPage.NextPage, lastPage)
	}
	// Erasure is scoped to each owner. Deleting the source notices must leave
	// the requester-side case, whose routing status is read independently.
	exec(`DELETE FROM managed_chat_takeover_notices WHERE tenant_id=?`, source.TenantID)
	items, err = onboarding.ListChatTakeovers(tenant.WithContext(ctx, requester), requester.CommunityID)
	must(err)
	if len(items) != 1 || items[0].ID != legacyWrite || items[0].Direction != "outgoing" {
		t.Fatalf("source notice erasure changed the requester's rows: %+v", items)
	}
}
