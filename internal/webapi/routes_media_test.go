// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	appdb "github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

type unavailableMediaWrites struct {
	storage.ObjectStorage
}

func (unavailableMediaWrites) Put(context.Context, string, string, []byte, string) (*storage.ObjectMeta, error) {
	return nil, errors.New("fixture object storage write failed")
}

func TestCommunityMediaHTTPIsolationAndLifecycle(t *testing.T) {
	local, err := storage.NewLocalFSStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exerciseSQLiteCommunityMedia(t, local, "local")
}

func TestMinIOCommunityMediaHTTPIsolationAndLifecycle(t *testing.T) {
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("S3_TEST_ENDPOINT is not configured")
	}
	objects, err := storage.NewS3(storage.S3Options{
		Endpoint: endpoint, Bucket: os.Getenv("S3_TEST_BUCKET"), Region: "us-east-1",
		AccessKey: os.Getenv("S3_TEST_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_TEST_SECRET_ACCESS_KEY"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("MYSQL_TEST_DSN") == "" {
		exerciseSQLiteCommunityMedia(t, objects, "s3")
		return
	}
	raw := isolatedMySQLWikiStore(t).DB
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = "media-" + database.NewUUIDv7Hex()
	if _, err = runner.Apply(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	manager := &appdb.Manager{DB: raw}
	platform := manager.PlatformDB()
	server := New(Deps{
		DB: manager, ControlPlane: true, Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\n"),
		Identity: identity.NewService(platform, database.DialectMySQL), TenantRepo: tenantstore.NewRepository(platform),
		Logger: webTestLogger(),
	})
	exerciseCommunityMediaHTTP(t, server, raw, database.DialectMySQL, objects, "s3")
}

func exerciseSQLiteCommunityMedia(t *testing.T, objects storage.ObjectStorage, backend string) {
	t.Helper()
	var db *sql.DB
	s := openP1WrapupServer(t, "", nil, nil, func(raw *sql.DB) { db = raw })
	if _, err := db.Exec(`CREATE TABLE media_objects(id TEXT,tenant_id TEXT,community_id TEXT,object_id TEXT UNIQUE,module TEXT,backend TEXT,name TEXT,content_type TEXT,size_bytes INTEGER,digest TEXT,status TEXT,created_ms INTEGER,due_ms INTEGER,PRIMARY KEY(tenant_id,module,community_id,id));
 CREATE TABLE forward_message_mappings(tenant_id TEXT,community_id TEXT,media_asset TEXT);`); err != nil {
		t.Fatal(err)
	}
	exerciseCommunityMediaHTTP(t, s, db, database.DialectSQLite, objects, backend)
}

func exerciseCommunityMediaHTTP(t *testing.T, s *Server, db *sql.DB, dialect database.Dialect, objects storage.ObjectStorage, backend string) {
	t.Helper()
	store := mediaassets.New(db, dialect, objects, backend, nil)
	s.deps.MediaAssets = store
	// The disposable fixtures own every row in their media tables.
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, `UPDATE media_objects SET status='deleting',due_ms=0 WHERE backend=?`, backend); err != nil {
			t.Error("mark fixture objects for cleanup:", err)
			return
		}
		if err := store.Collect(cleanup); err != nil {
			t.Error("remove fixture objects:", err)
		}
	})
	type user struct{ token, tid, community, uid string }
	register := func(name string) user {
		code := "MEDIA-" + name
		if _, err := s.identitySvc.CreateInviteCode(t.Context(), "", code, 1, time.Hour); err != nil {
			t.Fatal(err)
		}
		p, err := s.identitySvc.RegisterWithInvite(t.Context(), code, name, name, "TestOnlyPassword123", name, "en-US", "", "")
		if err != nil {
			t.Fatal(err)
		}
		ctx := tenant.WithContext(t.Context(), tenant.Context{TenantID: p.Principal.TenantID})
		id, err := s.tenantRepo.DefaultCommunityID(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return user{p.AccessToken, p.Principal.TenantID, id, p.Principal.UserID}
	}
	a, b := register("alice"), register("bob")
	const logical = "0000000000007000800000000000aa55"
	path := func(u user) string { return "/api/v1/communities/" + u.community + "/media/" + logical }
	call := func(method, p string, data []byte, actor user, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "https://console.test"+p, bytes.NewReader(data))
		r.Header.Set("Origin", "https://console.test")
		r.Header.Set("Content-Type", "application/octet-stream")
		if actor.token != "" {
			r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: actor.token})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s -> %d want %d: %s", method, p, w.Code, status, w.Body.String())
		}
		return w
	}
	png := []byte("\x89PNG\r\n\x1a\nbytefixture")
	other := append(bytes.Clone(png), '2')
	call("PUT", path(a)+"?name=a.png", png, a, 200)
	call("PUT", path(a)+"?name=a.png", png, a, 200)
	call("PUT", path(a)+"?name=a.png", other, a, 409)
	call("PUT", path(b)+"?name=b.png", other, b, 200)
	objectKey := func(u user) string {
		t.Helper()
		var key string
		err := db.QueryRowContext(t.Context(), `SELECT object_id FROM media_objects
			WHERE tenant_id=? AND community_id=? AND module=? AND id=? AND status='active'`,
			u.tid, u.community, mediaassets.CommunityMedia, logical).Scan(&key)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	keyA, keyB := objectKey(a), objectKey(b)
	if keyA == keyB {
		t.Fatal("the same media ID shared a physical object across tenants")
	}
	ownerCtx := tenant.WithContext(t.Context(), tenant.Context{TenantID: a.tid, ActorID: a.uid})
	extraID, err := s.identitySvc.SaveCommunity(ownerCtx, "", identity.CommunityEdit{Name: "Scope", Slug: "scope", Locale: "en-US", Policy: tenant.AdminSyncModerator}, nil)
	if err != nil {
		t.Fatal(err)
	}
	extra := a
	extra.community = extraID
	call("PUT", path(extra)+"?name=extra.png", other, a, 200)
	c := register("carol")
	invite, err := s.identitySvc.InviteTeammate(ownerCtx, "carol", identity.TeamAssignment{Role: tenant.RoleAnalyst, CommunityIDs: []string{extraID}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.identitySvc.RespondTeamInvite(t.Context(), c.uid, invite, true, nil); err != nil {
		t.Fatal(err)
	}
	scoped, err := s.identitySvc.SwitchTenant(t.Context(), c.token, a.tid, "", "")
	if err != nil {
		t.Fatal(err)
	}
	c.token = scoped.AccessToken
	call("GET", path(extra), nil, c, 200)
	call("GET", path(a), nil, c, 403)
	call("DELETE", path(extra), nil, c, 403)
	call("DELETE", path(extra), nil, a, 200)
	call("GET", path(a), nil, user{}, 401)
	call("GET", path(a), nil, b, 404)
	call("PUT", path(a)+"?name=a.png", other, b, 404)
	call("DELETE", path(a), nil, b, 200)
	w := call("GET", path(a), nil, a, 200)
	if !bytes.Equal(w.Body.Bytes(), png) || w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("private payload or response policy mismatch")
	}
	call("DELETE", path(a), nil, a, 200)
	call("GET", path(a), nil, a, 404)
	if err := store.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if exists, err := objects.Exists(ownerCtx, mediaassets.CommunityMedia, keyA); err != nil || exists {
		t.Fatalf("deleted tenant object remains in storage: %v, %v", exists, err)
	}
	bCtx := tenant.WithContext(t.Context(), tenant.Context{TenantID: b.tid})
	if data, err := objects.Get(bCtx, mediaassets.CommunityMedia, keyB); err != nil || !bytes.Equal(data, other) {
		t.Fatalf("the other tenant's object changed in storage: %v", err)
	}
	if w := call("GET", path(b), nil, b, 200); !bytes.Equal(w.Body.Bytes(), other) {
		t.Fatal("other tenant affected by cleanup")
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM media_objects WHERE tenant_id=?`, a.tid).Scan(&n); err != nil || n != 0 {
		t.Fatal("deleted asset not collected")
	}
	call("PUT", path(a)+"?name=untrusted.html", []byte("<html></html>"), a, 422)

	t.Run("staged upload resume stays within its community", func(t *testing.T) {
		const resumedDue, siblingDue int64 = 1000, 2000
		const filename = "resume.png"
		stagedID := database.NewUUIDv7Hex()
		resumedKey, siblingKey := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
		seed := func(community, key string, data []byte, due int64) {
			t.Helper()
			_, err := db.ExecContext(t.Context(), `INSERT INTO media_objects
 (id,tenant_id,community_id,object_id,module,backend,name,content_type,size_bytes,digest,status,created_ms,due_ms)
 VALUES(?,?,?,?,?,?,?,'image/png',?,?,'staging',?,?)`,
				stagedID, a.tid, community, key, mediaassets.CommunityMedia, backend, filename, len(data), mediaassets.Digest(data), time.Now().UnixMilli(), due)
			if err != nil {
				t.Fatal(err)
			}
		}
		seed(a.community, resumedKey, png, resumedDue)
		seed(extra.community, siblingKey, other, siblingDue)

		state := func(community, key string) (string, int64) {
			t.Helper()
			var status string
			var due int64
			err := db.QueryRowContext(t.Context(), `SELECT status,due_ms FROM media_objects
 WHERE tenant_id=? AND community_id=? AND module=? AND id=? AND object_id=?`,
				a.tid, community, mediaassets.CommunityMedia, stagedID, key).Scan(&status, &due)
			if err != nil {
				t.Fatal(err)
			}
			return status, due
		}

		unavailable := mediaassets.New(db, dialect, unavailableMediaWrites{objects}, backend, nil)
		if _, err := unavailable.Upload(ownerCtx, a.community, stagedID, filename, png); !errors.Is(err, mediaassets.ErrUnavailable) {
			t.Fatalf("expected a staged upload after storage failure, got %v", err)
		}
		if status, due := state(a.community, resumedKey); status != "staging" || due <= resumedDue {
			t.Fatalf("resumed upload did not refresh its staging deadline: status=%s due_ms=%d", status, due)
		}
		if status, due := state(extra.community, siblingKey); status != "staging" || due != siblingDue {
			t.Fatalf("retry changed another community's staging deadline: status=%s due_ms=%d", status, due)
		}

		if _, err := store.Upload(ownerCtx, a.community, stagedID, filename, png); err != nil {
			t.Fatal(err)
		}
		if status, due := state(a.community, resumedKey); status != "active" || due != 0 {
			t.Fatalf("resumed upload did not complete: status=%s due_ms=%d", status, due)
		}
		if status, due := state(extra.community, siblingKey); status != "staging" || due != siblingDue {
			t.Fatalf("completion changed another community's staging record: status=%s due_ms=%d", status, due)
		}
	})
}
