package mediaassets

import (
	"database/sql"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	_ "modernc.org/sqlite"
)

func TestAdoptLocalMediaPreservesIDsAndChecksDestination(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec("CREATE TABLE media_objects (id TEXT,name TEXT,content_type TEXT,size_bytes INTEGER,digest TEXT,created_ms INTEGER,tenant_id TEXT,community_id TEXT,module TEXT,object_id TEXT PRIMARY KEY,backend TEXT,status TEXT)")
	if err != nil {
		t.Fatal(err)
	}
	source, err := storage.NewLocalFSStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dest, err := storage.NewLocalFSStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tc := tenant.Context{TenantID: tenant.DefaultTenantID, CommunityID: tenant.DefaultCommunityID}
	ctx := tenant.WithContext(t.Context(), tc)
	const key = "000000000000700080000000000000a1"
	const module = "wiki-cover"
	data := []byte("original fixture")
	if _, err = source.Put(ctx, module, key, data, "image/png"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO media_objects(id,name,content_type,size_bytes,digest,created_ms,tenant_id,community_id,module,object_id,backend,status) VALUES(?,?,?,?,?,0,?,?,?,?,'local','active')", key, "fixture.png", "image/png", len(data), Digest(data), tc.TenantID, tc.CommunityID, module, key); err != nil {
		t.Fatal(err)
	}
	if _, err = dest.Put(ctx, module, key, []byte("another object"), "image/png"); err != nil {
		t.Fatal(err)
	}
	if n, err := copyLocalMedia(ctx, db, source, dest, "s3-test"); err == nil || n != 0 {
		t.Fatal("conflicting destination accepted", n, err)
	}
	if err = dest.Delete(ctx, module, key); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 0} {
		if n, err := copyLocalMedia(ctx, db, source, dest, "s3-test"); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
	for _, s := range []storage.ObjectStorage{source, dest} {
		b, err := s.Get(ctx, module, key)
		if err != nil || string(b) != string(data) {
			t.Fatal("object unavailable", err)
		}
	}
	var backend string
	if err = db.QueryRow("SELECT backend FROM media_objects WHERE tenant_id=? AND object_id=?", tc.TenantID, key).Scan(&backend); err != nil || backend != "s3-test" {
		t.Fatal(backend, err)
	}
}
