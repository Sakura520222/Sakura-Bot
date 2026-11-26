// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rolegrants"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
)

func TestMySQLTimedCustomRolesHTTP(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	migrations := slices.DeleteFunc(tenantstore.P0Migrations(), func(m database.Migration) bool { return m.Version > 37 })
	runner, e := database.NewMigrationRunner(migrations...)
	must(e)
	runner.LockName = "role-" + database.NewUUIDv7Hex()
	_, e = runner.Apply(ctx, raw)
	must(e)
	mgr := &db.Manager{DB: raw}
	pdb := mgr.PlatformDB()
	ident := identity.NewService(pdb, database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	a, c1, e := repo.CreateTenant(ctx, "govern-a", "A", "en-US", "UTC")
	must(e)
	b, cb, e := repo.CreateTenant(ctx, "govern-b", "B", "en-US", "UTC")
	must(e)
	c2 := database.NewUUIDv7Hex()
	_, e = raw.ExecContext(ctx, `INSERT INTO communities(id,tenant_id,slug,name) VALUES(?,?,'extra','extra')`, c2, a.ID)
	must(e)
	actor := func(tid, role string) *identity.SessionTokens {
		t.Helper()
		uid := database.NewUUIDv7Hex()
		_, e := raw.ExecContext(ctx, `INSERT INTO platform_users(id,username,display_name,status) VALUES(?,?,?,'active')`, uid, uid, "fixture")
		must(e)
		_, e = raw.ExecContext(ctx, `INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,?,'active')`, tid, uid, role)
		must(e)
		p, e := ident.IssueSessionForPrincipal(ctx, identity.Principal{UserID: uid, TenantID: tid, Roles: []string{role}}, "192.0.2.2", "fixture")
		must(e)
		return p
	}
	owner, other := actor(a.ID, tenant.RoleTenantOwner), actor(b.ID, tenant.RoleTenantOwner)
	admin, limited, broad := actor(a.ID, tenant.RoleTenantAdmin), actor(a.ID, tenant.RoleCommunityMember), actor(a.ID, tenant.RoleAuditor)
	_, e = raw.ExecContext(ctx, `INSERT INTO team_community_grants(tenant_id,user_id,community_id,role) VALUES(?,?,?,'analyst')`, a.ID, limited.Principal.UserID, c1.ID)
	must(e)
	local, e := storage.NewLocalFSStorage(t.TempDir())
	must(e)
	media := mediaassets.New(raw, database.DialectMySQL, local, "localfs", billing.NewService(pdb, database.DialectMySQL))
	s := New(Deps{DB: mgr, Identity: ident, TenantRepo: repo, MediaAssets: media, Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"), ControlPlane: true, Logger: webTestLogger()})
	call := func(method, path string, user *identity.SessionTokens, body any, want int, out any) {
		t.Helper()
		var src []byte
		if data, ok := body.([]byte); ok {
			src = data
		} else {
			var err error
			src, err = json.Marshal(body)
			must(err)
		}
		r := httptest.NewRequest(method, "https://console.test"+path, bytes.NewReader(src))
		r.Header.Set("Origin", "https://console.test")
		r.Header.Set("Content-Type", "application/json")
		if user != nil {
			r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: user.AccessToken})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d: %s, want %d", method, path, w.Code, w.Body.String(), want)
		}
		if out != nil {
			var env struct{ Data json.RawMessage }
			must(json.Unmarshal(w.Body.Bytes(), &env))
			must(json.Unmarshal(env.Data, out))
		}
	}
	community := func(cid string) string { return "/api/v1/communities/" + cid }
	const roles = "/api/v1/team/business-roles"
	const grants = "/api/v1/team/business-grants"
	content := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	upload := func(user *identity.SessionTokens, cid, id string, status int) {
		t.Helper()
		call("PUT", community(cid)+"/media/"+id+"?name=fixture.png", user, content, status, nil)
	}
	uid := limited.Principal.UserID
	call("GET", roles, nil, nil, 401, nil)
	call("GET", roles, admin, nil, 403, nil)
	for _, priv := range []string{"tenant_owner", "platform.ops", "billing.manage", "ai.byok.manage", "agent.approval.l3", "wiki.publish", "team.manage", "rule.delete"} {
		call("POST", roles, owner, rolegrants.Definition{Name: "forbidden", Permissions: []string{priv}}, 400, nil)
	}
	var r rolegrants.Role
	call("POST", roles, owner, rolegrants.Definition{Name: "Editorial team", Permissions: []string{rolegrants.WikiEdit, rolegrants.MediaUpload}}, 201, &r)
	effective := func(user *identity.SessionTokens, cid string) []string {
		t.Helper()
		var p []string
		call("GET", community(cid)+"/business-permissions", user, nil, 200, &p)
		return p
	}
	if p := effective(limited, c1.ID); len(p) != 0 {
		t.Fatalf("unexpected grants: %v", p)
	}
	aid := database.NewUUIDv7Hex()
	upload(limited, c1.ID, aid, 403)
	var g rolegrants.Grant
	assign := rolegrants.Assignment{Role: r.ID, Subject: uid}
	call("POST", grants, other, assign, 404, nil)
	assign.Community = cb.ID
	call("POST", grants, owner, assign, 404, nil)
	assign.Community = c2
	call("POST", grants, owner, assign, 404, nil)
	assign.Community = ""
	call("POST", grants, owner, assign, 200, &g)
	if p := effective(limited, c1.ID); !slices.Contains(p, rolegrants.MediaUpload) || len(p) != 2 {
		t.Fatalf("wrong grants %v", p)
	}
	if p := effective(limited, c2); len(p) != 0 {
		t.Fatal("tenant scope expanded past community membership")
	}
	upload(limited, c1.ID, aid, 200)
	upload(limited, c2, database.NewUUIDv7Hex(), 403)
	upload(other, c1.ID, database.NewUUIDv7Hex(), 404)
	call("DELETE", community(c1.ID)+"/media/"+aid, limited, nil, 403, nil)
	var sp struct{ ID string }
	call("POST", community(c1.ID)+"/wiki-spaces", owner, map[string]string{"slug": "custom-role", "name": "Fixture"}, 201, &sp)
	work := community(c1.ID) + "/wiki-spaces/" + sp.ID
	ownerCtx := tenant.WithContext(ctx, tenant.Context{TenantID: a.ID, CommunityID: c1.ID, ActorID: owner.Principal.UserID, Roles: owner.Principal.Roles})
	source, e := repo.BindManagedChat(ownerCtx, c1.ID, -1000043012345, tenant.ChatTypeChannel, "fixture", "")
	must(e)
	archive := knowledgearchive.NewStore(pdb.Scoped(), database.DialectMySQL)
	_, e = archive.SetEnabled(ownerCtx, *source, true)
	must(e)
	at := time.Now().Unix() + 1
	must(archive.Apply(ownerCtx, *source, at, []knowledgearchive.Mutation{{MessageID: 4, PublishedAt: at, ChangedAt: at, Text: "fixture evidence", ProtectionKnown: true}}))
	_, e = s.deps.WikiSpaces.SetGrant(ownerCtx, c1.ID, sp.ID, source.ID, 0, true)
	must(e)
	var refs []wikispaces.Evidence
	call("GET", work+"/sources/"+source.ID, limited, nil, 200, &refs)
	if len(refs) != 1 {
		t.Fatal("missing checked source")
	}
	entry := wikispaces.DraftInput{Key: "member-draft", Title: "Editorial draft", Slug: "editorial", Markdown: "Reviewed fixture evidence.", Evidence: refs}
	var mine, theirsDraft wikispaces.Revision
	call("POST", work+"/revisions", limited, entry, 201, &mine)
	entry.Key = "owner-draft"
	call("POST", work+"/revisions", owner, entry, 201, &theirsDraft)
	call("POST", work+"/revisions/"+theirsDraft.ID+"/review", limited, map[string]bool{"approve": true}, 403, nil)
	call("GET", work+"/revisions", limited, nil, 200, nil)
	call("GET", work+"/revisions", broad, nil, 403, nil)
	call("POST", work+"/withdraw", limited, map[string]int{"version": 1}, 403, nil)
	call("GET", roles, limited, nil, 403, nil)
	call("PUT", roles+"/"+r.ID, owner, rolegrants.Definition{Name: "Reviewers", Version: r.Version, Permissions: []string{rolegrants.WikiReview}}, 200, &r)
	call("POST", work+"/revisions/"+mine.ID+"/review", limited, map[string]bool{"approve": true}, 403, nil)
	call("POST", work+"/revisions/"+theirsDraft.ID+"/review", limited, map[string]bool{"approve": true}, 200, nil)
	entry.Key = "after-downgrade"
	call("POST", work+"/revisions", limited, entry, 403, nil)
	upload(limited, c1.ID, database.NewUUIDv7Hex(), 403)
	call("PUT", roles+"/"+r.ID, owner, rolegrants.Definition{Name: "stale", Version: 1, Permissions: []string{rolegrants.MediaUpload}}, 409, nil)
	call("DELETE", grants+"/"+g.ID, other, map[string]int{"version": 1}, 404, nil)
	call("DELETE", grants+"/"+g.ID, owner, map[string]int64{"version": g.Version}, 200, nil)
	call("GET", work+"/revisions", limited, nil, 403, nil)
	var now int64
	must(raw.QueryRowContext(ctx, `SELECT CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED)`).Scan(&now))
	scoped := rolegrants.Assignment{Role: r.ID, Subject: broad.Principal.UserID, Community: c1.ID, Expires: now + 2200}
	var timed rolegrants.Grant
	call("POST", grants, owner, scoped, 200, &timed)
	call("GET", work+"/revisions", broad, nil, 200, nil)
	if p := effective(broad, c2); len(p) != 0 {
		t.Fatal("community grant widened to tenant")
	}
	time.Sleep(2250 * time.Millisecond)
	call("GET", work+"/revisions", broad, nil, 403, nil)
	var info rolegrants.Overview
	call("GET", roles, owner, nil, 200, &info)
	if len(info.Events) < 5 || !slices.ContainsFunc(info.Grants, func(gr rolegrants.Grant) bool { return gr.ID == timed.ID && gr.State == "expired" }) {
		t.Fatal("audit or expiry missing")
	}
	// Reusing the old access cookie after a membership change must not revive a grant.
	scoped.Expires = 0
	scoped.Version = timed.Version
	call("POST", grants, owner, scoped, 200, &timed)
	_, e = raw.ExecContext(ctx, `UPDATE tenant_members SET updated_at=CURRENT_TIMESTAMP(6),role='analyst' WHERE tenant_id=? AND user_id=?`, a.ID, broad.Principal.UserID)
	must(e)
	call("GET", work+"/revisions", broad, nil, 403, nil)
	call("DELETE", roles+"/"+r.ID, owner, map[string]int64{"version": r.Version}, 200, nil)
	scoped.Version = timed.Version
	call("POST", grants, owner, scoped, 404, nil)
	var count int
	must(raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM business_role_audit WHERE tenant_id=? AND action='role.disable'`, a.ID).Scan(&count))
	if count != 1 {
		t.Fatal("missing role disabling audit")
	}
	// A failed audit record rolls back the owner mutation itself.
	_, e = raw.ExecContext(ctx, `CREATE TRIGGER deny_role_audit BEFORE INSERT ON business_role_audit FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='audit test unavailable'`)
	must(e)
	call("POST", roles, owner, rolegrants.Definition{Name: "rollback", Permissions: []string{rolegrants.WikiEdit}}, 503, nil)
	must(raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM business_roles WHERE tenant_id=? AND name='rollback'`, a.ID).Scan(&count))
	if count != 0 {
		t.Fatal("unaudited role persisted")
	}
	var theirs rolegrants.Overview
	call("GET", roles, other, nil, 200, &theirs)
	if len(theirs.Roles)+len(theirs.Grants)+len(theirs.Events) != 0 {
		t.Fatal("foreign audit disclosed")
	}
}
