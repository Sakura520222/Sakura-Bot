// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package lifecycle

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
	"github.com/go-sql-driver/mysql"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	_ "modernc.org/sqlite"
)

const fixture = `
CREATE TABLE tenants(id TEXT PRIMARY KEY,slug TEXT,name TEXT,status TEXT,default_locale TEXT,timezone TEXT,created_at TEXT,updated_at TEXT);
CREATE TABLE communities(id TEXT PRIMARY KEY,tenant_id TEXT,slug TEXT,name TEXT,locale TEXT,telegram_admin_sync_policy TEXT,created_at TEXT,updated_at TEXT);
CREATE TABLE platform_users(id TEXT PRIMARY KEY,username TEXT,display_name TEXT,status TEXT,locale TEXT,timezone TEXT,is_platform_owner INTEGER,created_at TEXT,updated_at TEXT);
CREATE TABLE tenant_members(tenant_id TEXT,user_id TEXT,role TEXT,status TEXT,created_at TEXT,updated_at TEXT);
CREATE TABLE auth_sessions(id TEXT,tenant_id TEXT,revoked_at TEXT);
CREATE TABLE tenant_configs(tenant_id TEXT,namespace TEXT,version INTEGER,payload TEXT,updated_at TEXT);
CREATE TABLE usage_ledger(tenant_id TEXT,public_id TEXT,entry_type TEXT,amount_micros INTEGER,balance_after_micros INTEGER,created_at TEXT,idempotency_key TEXT,reference_id TEXT,note TEXT);
CREATE TABLE billing_accounts(tenant_id TEXT,available_balance_micros INTEGER,reserved_exposure_micros INTEGER DEFAULT 0);
CREATE TABLE media_objects(tenant_id TEXT,community_id TEXT,module TEXT,id TEXT,object_id TEXT,backend TEXT,name TEXT,content_type TEXT,size_bytes INTEGER,digest TEXT,status TEXT,created_ms INTEGER,due_ms INTEGER);
CREATE TABLE tenant_erasure_jobs(tenant_id TEXT PRIMARY KEY,receipt TEXT,phase TEXT,requested_at INTEGER,deadline INTEGER,due_at INTEGER,lease_id TEXT DEFAULT '',reason_code TEXT DEFAULT '',object_backend TEXT,vector_backend TEXT);
CREATE TABLE tenant_exports(id TEXT PRIMARY KEY,tenant_id TEXT,requested_by TEXT,state TEXT,created_at INTEGER,expires_at INTEGER,due_at INTEGER,generation TEXT DEFAULT '',parts INTEGER DEFAULT 0,byte_count INTEGER DEFAULT 0,backend TEXT,ticket_hash TEXT DEFAULT '',ticket_until INTEGER DEFAULT 0,reason_code TEXT DEFAULT '');
CREATE TABLE erased_financial_records(receipt TEXT,category TEXT,record_ref TEXT,event_time TEXT,event_type TEXT,amount_micros INTEGER,balance_micros INTEGER,currency TEXT,provider TEXT,purge_after INTEGER DEFAULT 0,PRIMARY KEY(receipt,category,record_ref));
CREATE TABLE tenant_storage_locations(tenant_id TEXT REFERENCES tenants(id) ON DELETE CASCADE,kind TEXT,backend TEXT,swept INTEGER DEFAULT 0,PRIMARY KEY(tenant_id,kind,backend));
`

func TestTenantExportAndErasure(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA foreign_keys=ON;" + fixture); err != nil {
		t.Fatal(err)
	}
	exerciseLifecycle(t, db, database.DialectSQLite)
}
func TestMySQLTenantLifecycle(t *testing.T) {
	exerciseLifecycle(t, openLifecycleMySQL(t), database.DialectMySQL)
}

func openLifecycleMySQL(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN not configured")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := "sakura_lifecycle_test_" + database.NewUUIDv7Hex()
	if _, err = admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Error(err)
		}
	})
	cfg.DBName = name
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = name
	if _, err = runner.Apply(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func lifecycleTenant(t *testing.T, db *sql.DB, name string) (context.Context, string, string) {
	t.Helper()
	repo := tenantstore.NewRepository(database.NewPlatformDB(db))
	ten, community, err := repo.CreateTenant(t.Context(), name, name, "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	actor := database.NewUUIDv7Hex()
	at := time.Now().UTC().Format("2006-01-02 15:04:05.000000")
	if _, err = db.Exec(`INSERT INTO platform_users(id,username,display_name,status,locale,timezone,is_platform_owner,created_at,updated_at) VALUES(?,?,?,'active','en-US','UTC',FALSE,?,?)`, actor, name, name, at, at); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO tenant_members(tenant_id,user_id,role,status,created_at,updated_at) VALUES(?,?,'tenant_owner','active',?,?)`, ten.ID, actor, at, at); err != nil {
		t.Fatal(err)
	}
	return tenant.WithContext(t.Context(), tenant.Context{TenantID: ten.ID, ActorID: actor}), ten.ID, community.ID
}

var errInterruptedExport = errors.New("fixture interrupted export")

type interruptedExportStorage struct {
	storage.ObjectStorage
	storage.ModuleEraser
	firstPart string
}

func (s *interruptedExportStorage) Put(ctx context.Context, module, id string, data []byte, contentType string) (*storage.ObjectMeta, error) {
	if s.firstPart != "" {
		return nil, errInterruptedExport
	}
	meta, err := s.ObjectStorage.Put(ctx, module, id, data, contentType)
	if err == nil {
		s.firstPart = id
	}
	return meta, err
}

func exerciseExportRetry(t *testing.T, svc *Service, owner, other context.Context, tid, id string, clock *time.Time) {
	t.Helper()
	objects := svc.objects
	interrupted := &interruptedExportStorage{ObjectStorage: objects, ModuleEraser: objects.(storage.ModuleEraser)}
	svc.objects = interrupted
	worked, err := svc.Step(t.Context())
	svc.objects = objects
	if !worked || !errors.Is(err, errInterruptedExport) {
		t.Fatalf("interrupted export: worked=%v err=%v", worked, err)
	}
	scope := module(id)
	part, err := objects.Get(owner, scope, interrupted.firstPart)
	if err != nil || len(part) != partSize {
		t.Fatalf("first part was not staged: bytes=%d err=%v", len(part), err)
	}

	// Keep more leftovers than a single purge can remove, including parts from
	// previous attempts. Nothing should be published after only one batch.
	for n := range 128 {
		if _, err = objects.Put(owner, scope, partKey("abandoned", n), []byte("old"), "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	sibling := module(database.NewUUIDv7Hex())
	const sentinel = "keep this part"
	if _, err = objects.Put(owner, sibling, interrupted.firstPart, []byte(sentinel), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if _, err = objects.Put(other, scope, interrupted.firstPart, []byte(sentinel), "text/plain"); err != nil {
		t.Fatal(err)
	}

	readState := func() (state, generation string) {
		t.Helper()
		if err := svc.db.QueryRowContext(t.Context(), `SELECT state,generation FROM tenant_exports WHERE tenant_id=? AND id=?`, tid, id).Scan(&state, &generation); err != nil {
			t.Fatal(err)
		}
		return state, generation
	}
	if state, generation := readState(); state != "queued" || partKey(generation, 0) != interrupted.firstPart {
		t.Fatalf("failed generation was not queued: state=%s generation=%s", state, generation)
	}
	step := func() {
		t.Helper()
		if worked, err := svc.Step(t.Context()); err != nil || !worked {
			t.Fatalf("export recovery: worked=%v err=%v", worked, err)
		}
	}
	*clock = clock.Add(time.Minute)
	step()
	state, generation := readState()
	if state != "queued" || partKey(generation, 0) == interrupted.firstPart {
		t.Fatalf("partial cleanup did not requeue the export: state=%s generation=%s", state, generation)
	}
	if exists, err := objects.Exists(owner, scope, partKey(generation, 0)); err != nil || exists {
		t.Fatalf("new generation wrote before cleanup finished: exists=%v err=%v", exists, err)
	}

	// Resume the same cleanup after an owner left a building lease behind.
	if _, err = svc.db.ExecContext(t.Context(), `UPDATE tenant_exports SET state='building',due_at=? WHERE tenant_id=? AND id=? AND generation=?`, clock.Add(jobLease).Unix(), tid, id, generation); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(jobLease)
	for range 4 {
		step()
		if state, _ = readState(); state == "ready" {
			break
		}
	}
	if state != "ready" {
		t.Fatalf("export did not recover: state=%s", state)
	}
	for _, key := range []string{interrupted.firstPart, partKey("abandoned", 127)} {
		if exists, err := objects.Exists(owner, scope, key); err != nil || exists {
			t.Fatalf("stale part survived: key=%s exists=%v err=%v", key, exists, err)
		}
	}
	if part, err := objects.Get(owner, sibling, interrupted.firstPart); err != nil || string(part) != sentinel {
		t.Fatalf("sibling export was affected: %v", err)
	}
	if part, err := objects.Get(other, scope, interrupted.firstPart); err != nil || string(part) != sentinel {
		t.Fatalf("other tenant was affected: %v", err)
	}
}

func seedS3ErasureResidue(t *testing.T, ctx, other context.Context, opt storage.S3Options, tid string) func() {
	t.Helper()
	endpoint, err := url.Parse(opt.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	s3, err := minio.NewCore(endpoint.Host, &minio.Options{
		Secure: endpoint.Scheme == "https", Region: opt.Region,
		Creds: credentials.NewStaticV4(opt.AccessKey, opt.SecretKey, opt.SessionToken),
	})
	if err != nil {
		t.Fatal(err)
	}
	versioning, err := s3.GetBucketVersioning(ctx, opt.Bucket)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "tenants/" + tid + "/"
	objects := minio.ListObjectsOptions{Prefix: prefix, Recursive: true, WithVersions: versioning.Status == minio.Enabled || versioning.Status == minio.Suspended}
	if objects.WithVersions {
		object, err := storage.BuildTenantObjectKey(ctx, "orphan", "old-object")
		if err != nil {
			t.Fatal(err)
		}
		if err := s3.RemoveObject(ctx, opt.Bucket, object, minio.RemoveObjectOptions{}); err != nil {
			t.Fatal(err)
		}
		var marker bool
		var versions int
		for entry := range s3.Client.ListObjects(ctx, opt.Bucket, objects) {
			if entry.Err != nil {
				t.Fatal(entry.Err)
			}
			if entry.Key != object {
				continue
			}
			if entry.IsDeleteMarker {
				marker = true
			} else {
				versions++
			}
		}
		if !marker || (versioning.Status == minio.Enabled && versions != 2) {
			t.Fatalf("invalid S3 fixture: delete marker=%t, previous versions=%d", marker, versions)
		}
	}
	const partData = "incomplete fixture part"
	assertPart := func(ctx context.Context, key, upload string) {
		t.Helper()
		result, err := s3.ListObjectParts(ctx, opt.Bucket, key, upload, 0, 1)
		if err != nil || len(result.ObjectParts) != 1 || result.ObjectParts[0].PartNumber != 1 || result.ObjectParts[0].Size != int64(len(partData)) {
			t.Fatalf("expected S3 multipart fixture part: parts=%d err=%v", len(result.ObjectParts), err)
		}
	}
	startUpload := func(ctx context.Context) (key, upload string) {
		t.Helper()
		key, err := storage.BuildTenantObjectKey(ctx, "orphan", "incomplete-upload")
		if err != nil {
			t.Fatal(err)
		}
		upload, err = s3.NewMultipartUpload(ctx, opt.Bucket, key, minio.PutObjectOptions{})
		if err != nil || upload == "" {
			t.Fatalf("initiate S3 multipart fixture: %v", err)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if err := s3.AbortMultipartUpload(cleanup, opt.Bucket, key, upload); err != nil && minio.ToErrorResponse(err).Code != "NoSuchUpload" {
				t.Errorf("abort S3 multipart fixture: %v", err)
			}
		})
		part := strings.NewReader(partData)
		if _, err = s3.PutObjectPart(ctx, opt.Bucket, key, upload, 1, part, part.Size(), minio.PutObjectPartOptions{}); err != nil {
			t.Fatal(err)
		}
		assertPart(ctx, key, upload)
		return key, upload
	}
	key, upload := startUpload(ctx)
	otherKey, otherUpload := startUpload(other)
	return func() {
		for entry := range s3.Client.ListObjects(ctx, opt.Bucket, objects) {
			t.Fatalf("S3 object, version or delete marker remains after tenant erasure: marker=%t err=%v", entry.IsDeleteMarker, entry.Err)
		}
		if result, err := s3.ListObjectParts(ctx, opt.Bucket, key, upload, 0, 1); minio.ToErrorResponse(err).Code != "NoSuchUpload" {
			t.Fatalf("S3 multipart upload after tenant erasure: want NoSuchUpload, parts=%d err=%v", len(result.ObjectParts), err)
		}
		assertPart(other, otherKey, otherUpload)
		t.Logf("S3 tenant object inventory empty (include versions=%t), retired upload gone and other tenant upload intact", objects.WithVersions)
	}
}

func exerciseLifecycle(t *testing.T, db *sql.DB, dialect database.Dialect) {
	t.Helper()
	base := database.NewPlatformDB(db)
	repo := tenantstore.NewRepository(base)
	a, tid, cid := lifecycleTenant(t, db, "export-a")
	b, bid, bcommunity := lifecycleTenant(t, db, "export-b")
	var survivingNotice string
	const takeoverChat = -1004234512341
	if dialect == database.DialectSQLite {
		if _, err := db.Exec(`CREATE TABLE workflow_runs (id TEXT PRIMARY KEY, tenant_id TEXT,workflow_id TEXT,version INT,state TEXT,created_at INT,updated_at INT);
			CREATE TABLE workflow_event_archive (id TEXT PRIMARY KEY, tenant_id TEXT,workflow_id TEXT,version INT,state TEXT,created_at INT,updated_at INT)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO workflow_runs VALUES('live-run',?,'workflow',1,'done',1,2)`, tid); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO workflow_event_archive
			VALUES('archived-run',?,'workflow',1,'cancelled',1,2),('foreign-run',?,'workflow',1,'done',1,2)`, tid, bid); err != nil {
			t.Fatal(err)
		}
	}
	if dialect == database.DialectMySQL {
		for _, scope := range []context.Context{a, b} {
			if err := audit.AppendTenant(scope, base, audit.Entry{Action: "fixture.tenant", Actor: "system", Success: true}); err != nil {
				t.Fatal(err)
			}
			tc, err := tenant.RequireContext(scope)
			if err != nil {
				t.Fatal(err)
			}
			session := database.NewUUIDv7Hex()
			until := time.Now().UTC().Add(time.Hour)
			if _, err := db.ExecContext(scope, `INSERT INTO auth_sessions
				(id,user_id,tenant_id,access_hash,refresh_hash,csrf_token,access_until,refresh_until)
				VALUES (?,?,?,?,?,?,?,?)`, session, tc.ActorID, tc.TenantID, tokenDigest("access-"+session),
				tokenDigest("refresh-"+session), session, until, until); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(scope, `INSERT INTO assistant_replies(tenant_id,bot_id,update_id,chunks,evidence,expires_at)
				VALUES (?,456,901,'[]','[]',?)`, tc.TenantID, until.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(scope, `INSERT INTO assistant_reply_parts
				(tenant_id,bot_id,update_id,part_number,part_count,part_text) VALUES (?,456,901,0,1,'queued private answer')`, tc.TenantID); err != nil {
				t.Fatal(err)
			}
		}
		if err := audit.AppendPlatform(t.Context(), base, audit.Entry{Action: "fixture.platform.retained", Actor: "system", Success: true}); err != nil {
			t.Fatal(err)
		}
		spaces := wikispaces.New(base, dialect, billing.NewService(base, dialect))
		archive := knowledgearchive.NewStore(base.Scoped(), dialect)
		for i, site := range []struct {
			ctx             context.Context
			community, slug string
		}{{a, cid, "archived-wiki-a"}, {b, bcommunity, "archived-wiki-b"}} {
			sp, e := spaces.Create(site.ctx, site.community, site.slug, "Editorial")
			if e != nil {
				t.Fatal(e)
			}
			asset, e := repo.BindManagedChat(site.ctx, site.community, -1004234512340-int64(i), tenant.ChatTypeChannel, "Source", "")
			if e != nil {
				t.Fatal(e)
			}
			if i == 1 {
				survivingNotice = database.NewUUIDv7Hex()
				requester, err := tenant.RequireContext(a)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`INSERT INTO managed_chat_takeover_requests
					(id,tenant_id,community_id,actor_id,source_asset_id,telegram_chat_id,title,created_at_ms)
					VALUES(?,?,?,?,?,?,'Verified chat',1700000000000)`,
					survivingNotice, tid, cid, requester.ActorID, asset.ID, takeoverChat); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`INSERT INTO managed_chat_takeover_notices
					(request_id,tenant_id,community_id) VALUES(?,?,?)`, survivingNotice, bid, bcommunity); err != nil {
					t.Fatal(err)
				}
			}
			if _, e = archive.SetEnabled(site.ctx, *asset, true); e != nil {
				t.Fatal(e)
			}
			if e = archive.Apply(site.ctx, *asset, 1, []knowledgearchive.Mutation{{ProtectionKnown: true, MessageID: 1, PublishedAt: time.Now().Unix() + 1, Text: "evidence"}}); e != nil {
				t.Fatal(e)
			}
			if _, e = spaces.SetGrant(site.ctx, site.community, sp.ID, asset.ID, 0, true); e != nil {
				t.Fatal(e)
			}
			refs, e := spaces.Sources(site.ctx, site.community, sp.ID, asset.ID, 1)
			if e != nil {
				t.Fatal(e)
			}
			graph := []wikispaces.GraphItem{{Kind: "event", Label: site.slug + " reviewed event", Date: "2026-01-01", Evidence: 1}}
			if _, e = spaces.Draft(site.ctx, site.community, sp.ID, wikispaces.DraftInput{Slug: "article", Title: "News", Markdown: site.slug + " private draft", Key: "draft", Evidence: refs, Graph: graph}); e != nil {
				t.Fatal(e)
			}
		}
	}
	var obj storage.ObjectStorage
	var s3Options *storage.S3Options
	local, err := storage.NewLocalFSStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj = local
	if endpoint := os.Getenv("S3_TEST_ENDPOINT"); endpoint != "" {
		s3Options = &storage.S3Options{Endpoint: endpoint, Bucket: os.Getenv("S3_TEST_BUCKET"), Region: "us-east-1", AccessKey: os.Getenv("S3_TEST_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_TEST_SECRET_ACCESS_KEY")}
		s, err := storage.NewS3(*s3Options)
		if err != nil {
			t.Fatal(err)
		}
		obj = s
	}
	var vec interface {
		vectorstore.Store
		vectorstore.TenantEraser
	}
	l := vectorstore.NewLocal(t.TempDir())
	defer l.Close()
	vec = l
	if ep := os.Getenv("QDRANT_TEST_URL"); ep != "" {
		q, err := vectorstore.NewQdrant(ep, os.Getenv("QDRANT_TEST_API_KEY"))
		if err != nil {
			t.Fatal(err)
		}
		vec = q
	}
	// All scopes are randomly created here. Never use existing tenant identities.
	model := vectorstore.Model{ID: "lifecycle-fixture", Dimension: 2}
	putVec := func(ctx context.Context, id, c string) vectorstore.Scope {
		sc, err := vectorstore.NewScope(ctx, &tenant.ManagedChat{TenantID: id, CommunityID: c, ID: "asset"}, model)
		if err != nil {
			t.Fatal(err)
		}
		if err := vec.Upsert(ctx, sc, []vectorstore.Point{{ID: "doc", Text: "private fixture", Vector: []float32{1, 0}}}); err != nil {
			t.Fatal(err)
		}
		return sc
	}
	av, bv := putVec(a, tid, cid), putVec(b, bid, bcommunity)
	t.Cleanup(func() {
		cleanup := tenant.WithContext(context.Background(), tenant.Context{TenantID: bid})
		_ = vec.PurgeTenant(cleanup)
		for range 8 {
			done, _ := obj.(storage.TenantEraser).PurgeTenant(cleanup)
			if done {
				break
			}
		}
		if s3Options != nil && t.Failed() {
			cleanup := tenant.WithContext(context.Background(), tenant.Context{TenantID: tid})
			for range 8 {
				done, err := obj.(storage.TenantEraser).PurgeTenant(cleanup)
				if done || err != nil {
					break
				}
			}
		}
	})
	svc := New(base, dialect, obj, "fixture-object", vec, "fixture-vector")
	svc.FinancialRetentionDays = 365
	clock := time.Now().UTC()
	svc.now = func() time.Time { return clock }
	foo := database.NewUUIDv7Hex()
	blob := make([]byte, partSize+8192)
	if _, err = rand.Read(blob); err != nil {
		t.Fatal(err)
	}
	if _, err = obj.Put(a, "community-media", foo, blob, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	if _, err = obj.Put(b, "community-media", foo, []byte("keep other tenant"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if _, err = obj.Put(a, "orphan", "old-object", []byte("old version"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if _, err = obj.Put(a, "orphan", "old-object", []byte("new version"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	var checkS3Erasure func()
	if s3Options != nil {
		checkS3Erasure = seedS3ErasureResidue(t, a, b, *s3Options, tid)
	}
	sum := sha256.Sum256(blob)
	_, err = db.Exec(`INSERT INTO media_objects(tenant_id,community_id,module,id,object_id,backend,name,content_type,size_bytes,digest,status,created_ms,due_ms) VALUES(?,?,'community-media',?,?,'fixture-object','private.bin','application/octet-stream',?,?,'ready',0,0)`, tid, cid, foo, foo, len(blob), hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO tenant_configs(tenant_id,namespace,version,payload,updated_at) VALUES(?,'settings',1,?,?)`, tid, `{"enabled":true,"api_key":"sentinel-SECRET","password":"sentinel-SECRET"}`, clock.Format("2006-01-02 15:04:05"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO billing_accounts(tenant_id,available_balance_micros,reserved_exposure_micros) VALUES(?,237,0)`, tid)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO usage_ledger(tenant_id,public_id,entry_type,amount_micros,balance_after_micros,idempotency_key,reference_id,note,created_at) VALUES(?,?,'credit',237,237,'test-idem','','sentinel-SECRET',?)`, tid, database.NewUUIDv7Hex(), clock.Format("2006-01-02 15:04:05"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE future_scoped_fixture (tenant_id VARCHAR(64),data_value VARCHAR(64))"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO future_scoped_fixture(tenant_id,data_value) VALUES(?,'private'),(?,'other')", tid, bid); err != nil {
		t.Fatal(err)
	}
	forged := tenant.WithContext(t.Context(), tenant.Context{TenantID: tid, ActorID: "unauthenticated", Roles: []string{tenant.RoleTenantOwner}})
	if _, err = svc.RequestExport(forged); !errors.Is(err, ErrDenied) {
		t.Fatal("forged owner", err)
	}
	if err = svc.Schedule(a, bid); !errors.Is(err, ErrDenied) {
		t.Fatal("confirmation did not match bound tenant")
	}
	id, err := svc.RequestExport(a)
	if err != nil {
		t.Fatal(err)
	}
	again, err := svc.RequestExport(a)
	if err != nil || again != id {
		t.Fatal("duplicate export")
	}
	step := func() {
		t.Helper()
		ok, err := svc.Step(t.Context())
		if err != nil || !ok {
			t.Fatalf("step: %v %v", ok, err)
		}
	}
	if !t.Run("retry_cleans_partial_export", func(t *testing.T) {
		exerciseExportRetry(t, svc, a, b, tid, id, &clock)
	}) {
		return
	}
	ticket, err := svc.Ticket(a, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Download(b, id, ticket); !errors.Is(err, ErrMissing) {
		t.Fatal("cross tenant download", err)
	}
	d, err := svc.Download(a, id, ticket)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err = d.Stream(&buf); err != nil {
		t.Fatal(err)
	}
	if int64(buf.Len()) != d.Size || d.Size < partSize {
		t.Fatal("multipart export truncated")
	}
	z, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	media := false
	wikiDraft, wikiGraph, workflowHistory := false, false, false
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		if f.Name == "media/"+foo {
			media = bytes.Equal(body, blob)
		} else if strings.Contains(string(body), "sentinel-SECRET") || strings.Contains(string(body), bid) || strings.Contains(string(body), "archived-wiki-b private draft") {
			t.Fatal("export disclosed privileged or foreign data")
		}
		if f.Name == "data/wiki_space_revisions.ndjson" {
			wikiDraft = strings.Contains(string(body), "archived-wiki-a private draft")
		}
		if f.Name == "data/wiki_space_graph_items.ndjson" {
			wikiGraph = strings.Contains(string(body), "archived-wiki-a reviewed event") && !strings.Contains(string(body), "archived-wiki-b")
		}
		if f.Name == "data/workflow_runs.ndjson" {
			workflowHistory = strings.Count(string(body), "\n") == 2 &&
				strings.Contains(string(body), "live-run") && strings.Contains(string(body), "archived-run")
		}
	}
	if !media {
		t.Fatal("missing private media")
	}
	if dialect == database.DialectMySQL && (!wikiDraft || !wikiGraph) {
		t.Fatal("missing tenant Wiki draft or graph metadata")
	}
	if dialect == database.DialectSQLite && !workflowHistory {
		t.Fatal("live and archived rows did not share the original workflow history export")
	}
	clock = clock.Add(11 * time.Minute)
	if _, err = svc.Download(a, id, ticket); !errors.Is(err, ErrMissing) {
		t.Fatal("expired ticket accepted")
	}
	if err = svc.Schedule(a, tid); err != nil {
		t.Fatal(err)
	}
	if ok, _ := svc.Frozen(a, tid); !ok {
		t.Fatal("not frozen")
	}
	if err = svc.Cancel(a); err != nil {
		t.Fatal(err)
	}
	if ok, _ := svc.Frozen(a, tid); ok {
		t.Fatal("not restored")
	}
	if err = svc.Schedule(a, tid); err != nil {
		t.Fatal(err)
	}
	st, err := svc.State(a)
	if err != nil || st.Receipt == "" {
		t.Fatal("missing financial reference", err)
	}
	clock = clock.Add(Cooling + time.Minute)
	if err = svc.Cancel(a); !errors.Is(err, ErrState) {
		t.Fatal("late cancellation")
	}
	// An unsettled exposure must not be discarded. Recover after reconciliation.
	if _, err = db.Exec("UPDATE billing_accounts SET reserved_exposure_micros=1 WHERE tenant_id=?", tid); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Step(t.Context()); !errors.Is(err, errFinance) {
		t.Fatal("open finances erased", err)
	}
	if _, err = db.Exec("UPDATE billing_accounts SET reserved_exposure_micros=0 WHERE tenant_id=?", tid); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(2 * time.Minute)
	for n := 0; n < 30; n++ {
		var left int
		if err = db.QueryRow("SELECT COUNT(*) FROM tenants WHERE id=?", tid).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left == 0 {
			break
		}
		step()
	}
	for _, tab := range []string{"tenants", "future_scoped_fixture", "tenant_exports", "tenant_erasure_jobs", "tenant_configs", "tenant_storage_locations", "tenant_members", "media_objects"} {
		var n int
		k := "tenant_id"
		if tab == "tenants" {
			k = "id"
		}
		if err = db.QueryRow("SELECT COUNT(*) FROM "+tab+" WHERE "+k+"=?", tid).Scan(&n); err != nil || n != 0 {
			t.Fatalf("leftover %s: %d %v", tab, n, err)
		}
	}
	if survivingNotice != "" {
		var requests int
		if err := db.QueryRow(`SELECT COUNT(*) FROM managed_chat_takeover_requests WHERE tenant_id=?`, tid).Scan(&requests); err != nil || requests != 0 {
			t.Fatalf("erased tenant's takeover requests survived: %d %v", requests, err)
		}
		notices, err := tenantstore.NewOnboardingService(repo).ListChatTakeovers(b, bcommunity)
		if err != nil || len(notices) != 1 || notices[0].ID != survivingNotice ||
			notices[0].Title != "Verified chat" || notices[0].TelegramChatID != "-1004234512341" ||
			notices[0].Status != "superseded" || notices[0].CreatedAt.UnixMilli() != 1700000000000 {
			t.Fatalf("other tenant's legacy-written takeover notice was lost: %+v %v", notices, err)
		}
	}
	var closing int64
	if err = db.QueryRow("SELECT balance_micros FROM erased_financial_records WHERE receipt=? AND category='wallet'", st.Receipt).Scan(&closing); err != nil || closing != 237 {
		t.Fatalf("missing redacted wallet reference: %d %v", closing, err)
	}
	if found, err := obj.Exists(a, "orphan", "old-object"); err != nil || found {
		t.Fatal("orphan object survived", err)
	}
	if checkS3Erasure != nil {
		checkS3Erasure()
	}
	if content, err := obj.Get(b, "community-media", foo); err != nil || string(content) != "keep other tenant" {
		t.Fatal("foreign object lost", err)
	}
	if hits, err := vec.Search(a, av, []float32{1, 0}, 2); err != nil || len(hits) > 0 {
		t.Fatal("private vector survived", err)
	}
	if hits, err := vec.Search(b, bv, []float32{1, 0}, 2); err != nil || len(hits) != 1 {
		t.Fatal("foreign vector lost", err)
	}
	var keep int
	if dialect == database.DialectMySQL {
		for _, table := range []string{"wiki_spaces", "wiki_space_slugs", "wiki_publication_policies", "wiki_space_revisions", "wiki_space_evidence", "wiki_space_graph_items",
			"audit_events", "auth_sessions", "assistant_replies", "assistant_reply_parts"} {
			for _, v := range []struct {
				tid  string
				want int
			}{{tid, 0}, {bid, 1}} {
				var n int
				if e := db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE tenant_id=?", v.tid).Scan(&n); e != nil || n != v.want {
					t.Fatalf("tenant erasure %s: count=%d want=%d err=%v", table, n, v.want, e)
				}
			}
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE tenant_id IS NULL AND scope='platform' AND action='fixture.platform.retained'`).Scan(&keep); err != nil || keep != 1 {
			t.Fatalf("platform audit removed during tenant erasure: count=%d err=%v", keep, err)
		}
	}
	if err = db.QueryRow("SELECT COUNT(*) FROM future_scoped_fixture WHERE tenant_id=?", bid).Scan(&keep); err != nil || keep != 1 {
		t.Fatal("foreign data lost")
	}
}
