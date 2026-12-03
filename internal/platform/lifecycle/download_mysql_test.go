// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type exportWriteFunc func([]byte) (int, error)

func (f exportWriteFunc) Write(p []byte) (int, error) { return f(p) }

type exportReadObserver struct {
	storage.ObjectStorage
	storage.ModuleEraser
	afterRead func(int)
	reads     int
}

func (o *exportReadObserver) Get(ctx context.Context, module, id string) ([]byte, error) {
	b, err := o.ObjectStorage.Get(ctx, module, id)
	if err == nil {
		o.reads++
		o.afterRead(o.reads)
	}
	return b, err
}

func TestMySQLExportDownloadStopsWhenAuthorizationChanges(t *testing.T) {
	raw := openLifecycleMySQL(t)
	for _, tc := range []struct {
		name      string
		afterRead bool
		change    string
		want      error
	}{
		{name: "owner", change: "owner", want: ErrDenied},
		{name: "new-ticket", change: "ticket", want: ErrMissing},
		{name: "session", afterRead: true, change: "session", want: ErrDenied},
		{name: "deleting", change: "tenant", want: ErrState},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			owner, tid, _ := lifecycleTenant(t, raw, "download-"+tc.name)
			scope, err := tenant.RequireContext(owner)
			must(err)
			sid, gen := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
			_, err = raw.ExecContext(owner, `INSERT INTO auth_sessions
				(id,user_id,tenant_id,access_hash,refresh_hash,csrf_token,access_until,refresh_until)
				VALUES (?,?,?,?,?,?,?,?)`, sid, scope.ActorID, tid, tokenDigest("access-"+sid), tokenDigest("refresh-"+sid),
				sid, time.Now().UTC().Add(time.Hour), time.Now().UTC().Add(time.Hour))
			must(err)
			local, err := storage.NewLocalFSStorage(t.TempDir())
			must(err)
			objects := &exportReadObserver{ObjectStorage: local, ModuleEraser: local, afterRead: func(int) {}}
			svc := New(database.NewPlatformDB(raw), database.DialectMySQL, objects, "test-export", nil, "")
			id, err := svc.RequestExport(owner)
			must(err)
			_, err = local.Put(owner, module(id), partKey(gen, 0), make([]byte, partSize), "application/octet-stream")
			must(err)
			_, err = local.Put(owner, module(id), partKey(gen, 1), []byte("last-part"), "application/octet-stream")
			must(err)
			_, err = raw.ExecContext(owner, `UPDATE tenant_exports SET state='ready',generation=?,parts=2,byte_count=? WHERE tenant_id=? AND id=?`,
				gen, partSize+len("last-part"), tid, id)
			must(err)
			ticket, err := svc.Ticket(owner, id)
			must(err)
			stream, err := svc.DownloadForSession(owner, id, ticket, sid)
			must(err)
			change := func() {
				var err error
				switch tc.change {
				case "owner":
					_, err = raw.ExecContext(owner, "UPDATE tenant_members SET role='tenant_admin' WHERE tenant_id=? AND user_id=?", tid, scope.ActorID)
				case "ticket":
					_, err = svc.Ticket(owner, id)
				case "session":
					_, err = raw.ExecContext(owner, "UPDATE auth_sessions SET revoked_at=UTC_TIMESTAMP(6) WHERE tenant_id=? AND id=?", tid, sid)
				case "tenant":
					_, err = raw.ExecContext(owner, "UPDATE tenants SET status='deleting' WHERE id=?", tid)
				}
				must(err)
			}
			wantReads := 1
			if tc.afterRead {
				wantReads = 2
				objects.afterRead = func(n int) {
					if n == 2 {
						change()
					}
				}
			}
			var written int
			err = stream.Stream(exportWriteFunc(func(data []byte) (int, error) {
				written += len(data)
				if !tc.afterRead {
					change()
				}
				return len(data), nil
			}))
			if !errors.Is(err, tc.want) || written != partSize || objects.reads != wantReads {
				t.Fatalf("download after authorization change: wrote=%d reads=%d err=%v", written, objects.reads, err)
			}
		})
	}
}
