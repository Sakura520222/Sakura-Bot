// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package lifecycle

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/audit"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/configstore"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

func TestMySQLTenantExportContents(t *testing.T) {
	ctx := t.Context()
	raw := openLifecycleMySQL(t)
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
	must(wiki.NewStore(raw).Initialize(ctx))
	conn, err := raw.Conn(ctx)
	must(err)
	err = tenantstore.ExpandLegacyOnConnection(ctx, conn)
	must(conn.Close())
	must(err)
	pdb := database.NewPlatformDB(raw)
	a, aid, _ := lifecycleTenant(t, raw, "export-contents-a")
	b, bid, _ := lifecycleTenant(t, raw, "export-contents-b")
	const secret = "fixture-private-credential"
	seed := func(scope context.Context, tid, tag string) (revision, order string) {
		t.Helper()
		channel := "wiki-" + tag
		page, revision := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
		exec(`INSERT INTO wiki_channels(id,tenant_id,title,config,coverage,updated_at)
			VALUES(?,?,?,'{}','{}',UTC_TIMESTAMP(6))`, channel, tid, tag)
		exec(`INSERT INTO wiki_pages(id,channel_id,entity_key,title,slug,kind,topic,updated_at)
			VALUES(?,?,?,?,'article','topic','fixture',UTC_TIMESTAMP(6))`, page, channel, strings.Repeat("1", 64), tag)
		doc, err := json.Marshal(map[string]any{"title": tag, "claims": []map[string]any{{"text": "indexed", "notes": []string{tag + " full document"}}}})
		must(err)
		exec(`INSERT INTO wiki_page_revisions(id,channel_id,page_id,document,content_hash,search_text,approved,created_at)
			VALUES(?,?,?,?,?,'indexed',TRUE,UTC_TIMESTAMP(6))`, revision, channel, page, string(doc), strings.Repeat("2", 64))
		order = database.NewUUIDv7Hex()
		exec(`INSERT INTO payment_orders(id,tenant_id,provider,external_order_id,amount_micros,status) VALUES(?,?,'fixture',?,500000,'paid')`, order, tid, secret+tag)
		exec(`INSERT INTO billing_plan_purchases(order_id,tenant_id,plan_code,months,monthly_grant_micros,grace_days,starts_at,ends_at,next_grant_at,grants_posted)
			VALUES(?,?,'pro',3,10000,7,1700000000,1710000000,1701000000,1)`, order, tid)
		exec(`INSERT INTO billing_payment_movements(id,tenant_id,order_id,revision,object_id,kind,amount_micros,wallet_change,created_at,evidence)
			VALUES(?,?,?,1,?,'refund',200000,-100000,1700100000,?)`, database.NewUUIDv7Hex(), tid, order, secret, secret)
		tc, err := tenant.RequireContext(scope)
		must(err)
		must(audit.AppendTenant(scope, pdb, audit.Entry{Action: "fixture." + tag, Actor: tc.ActorID, Target: revision, Success: true}))
		return revision, order
	}
	revisionA, orderA := seed(a, aid, "local")
	revisionB, orderB := seed(b, bid, "foreign")
	// A row stamped with one tenant still needs that tenant's parent order.
	exec(`INSERT INTO billing_payment_movements(id,tenant_id,order_id,revision,object_id,kind,amount_micros,wallet_change,created_at)
		VALUES(?,?,?,2,?,'foreign_parent',1,1,1700100000)`, database.NewUUIDv7Hex(), aid, orderB, secret)
	exec(`INSERT INTO system_audit_logs(tenant_id,actor,action) VALUES(?,'fixture','legacy_platform_ambiguous')`, aid)
	must(audit.AppendPlatform(ctx, pdb, audit.Entry{Action: "fixture.platform", Actor: "system", Success: true}))
	exec(`INSERT INTO tenant_configs(tenant_id,namespace,version,payload) VALUES(?,?,1,?)`, aid, configstore.NamespaceForwarding,
		`{"forwarding":{"enabled":true,"show_default_footer":false,"api_key":"fixture-private-credential","rules":[{"token":"fixture-private-credential"}]}}`)

	var objects storage.ObjectStorage
	if endpoint := os.Getenv("S3_TEST_ENDPOINT"); endpoint != "" {
		objects, err = storage.NewS3(storage.S3Options{Endpoint: endpoint, Bucket: os.Getenv("S3_TEST_BUCKET"), Region: "us-east-1",
			AccessKey: os.Getenv("S3_TEST_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_TEST_SECRET_ACCESS_KEY")})
	} else {
		objects, err = storage.NewLocalFSStorage(t.TempDir())
	}
	must(err)
	svc := New(pdb, database.DialectMySQL, objects, "fixture-objects", nil, "")
	id, gen := database.NewUUIDv7Hex(), database.NewUUIDv7Hex()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(a), 5*time.Second)
		defer cancel()
		if _, err := objects.(storage.ModuleEraser).PurgeModule(cleanup, module(id)); err != nil {
			t.Error(err)
		}
	})
	parts, size, err := svc.build(a, aid, id, gen)
	must(err)
	var blob bytes.Buffer
	for i := range parts {
		part, err := objects.Get(a, module(id), partKey(gen, i))
		must(err)
		blob.Write(part)
	}
	archive, err := zip.NewReader(bytes.NewReader(blob.Bytes()), size)
	must(err)
	files := make(map[string]string)
	for _, f := range archive.File {
		r, err := f.Open()
		must(err)
		content, err := io.ReadAll(r)
		must(r.Close())
		must(err)
		files[f.Name] = string(content)
		for _, excluded := range []string{secret, revisionB, orderB, "foreign_parent", "fixture.foreign", "fixture.platform", "legacy_platform_ambiguous"} {
			if strings.Contains(files[f.Name], excluded) {
				t.Fatalf("%s includes out-of-scope data", f.Name)
			}
		}
	}
	if _, exists := files["data/system_audit_logs.ndjson"]; exists {
		t.Fatal("unclassified historical audit was included")
	}
	for file, want := range map[string][]string{
		"wiki_page_revisions":       {revisionA, `"document":{`, `"notes":["local full document"]`},
		"billing_plan_purchases":    {orderA, `"months":3`, `"starts_at":1700000000`, `"ends_at":1710000000`},
		"billing_payment_movements": {orderA, `"kind":"refund"`, `"wallet_change":-100000`},
		"audit_events":              {revisionA, "fixture.local"},
		"tenant_configs":            {`"forwarding":{"enabled":true,"show_default_footer":false}`},
	} {
		for _, value := range want {
			if !strings.Contains(files["data/"+file+".ndjson"], value) {
				t.Fatalf("%s does not contain %q", file, value)
			}
		}
	}
}
