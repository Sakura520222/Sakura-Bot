// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package integrations

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-sql-driver/mysql"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestSignatureCoversTimestampAndExactBody(t *testing.T) {
	signed := signature("test", "1", []byte("{ }"))
	if signed == signature("test", "2", []byte("{ }")) || signed == signature("test", "1", []byte("{}")) {
		t.Fatal("signature did not bind exact message and timestamp")
	}
}

func TestMySQLCommunityExternalAPI(t *testing.T) {
	raw := os.Getenv("MYSQL_TEST_DSN")
	if raw == "" {
		t.Skip("MYSQL_TEST_DSN is not configured")
	}
	cfg, err := mysql.ParseDSN(raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "sakura_api_test_" + database.NewUUIDv7Hex()
	if _, err := admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Error(err)
		}
	}()
	cfg.DBName = name
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = name
	if _, err := runner.Apply(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	pdb := database.NewPlatformDB(db)
	actor, err := identity.NewService(pdb, database.DialectMySQL).SetupLocalAdmin(t.Context(), "apiowner", "Owner", "Password-Integration-1")
	if err != nil {
		t.Fatal(err)
	}
	tc := tenant.Context{TenantID: tenant.DefaultTenantID, CommunityID: tenant.DefaultCommunityID, ActorID: actor.UserID}
	ctx := tenant.WithContext(t.Context(), tc)
	other, otherComm, err := tenantstore.NewRepository(pdb).CreateTenant(ctx, "other", "Other", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	ring, err := crypto.ParseKEKFromEnv(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(pdb, database.DialectMySQL, ring)
	now := time.Now().UTC()
	svc.now = func() time.Time { return now }
	svc.keyRPM = 2
	svc.tenantRPM = 2
	k, key, err := svc.CreateKey(ctx, tc.CommunityID, "Read assets", []string{"assets.read"}, now.Unix()+600)
	if err != nil {
		t.Fatal(err)
	}
	var digest []byte
	if err := db.QueryRow("SELECT token_hash FROM tenant_api_keys WHERE tenant_id=? AND id=?", tc.TenantID, k.ID).Scan(&digest); err != nil || len(digest) != 32 || bytes.Contains(digest, []byte(key)) {
		t.Fatal("stored credential", err)
	}
	principal, err := svc.Authenticate(t.Context(), key, tc.CommunityID, "assets.read")
	if err != nil || principal.Context.TenantID != tc.TenantID {
		t.Fatal(principal, err)
	}
	if _, err = svc.Authenticate(t.Context(), key, otherComm.ID, "assets.read"); !errors.Is(err, ErrDenied) {
		t.Fatal("community scope", err)
	}
	if _, err = svc.Authenticate(t.Context(), key, tc.CommunityID, "workflows.run"); !errors.Is(err, ErrScope) {
		t.Fatal("API action scope", err)
	}
	bctx := tenant.WithContext(ctx, tenant.Context{TenantID: other.ID, ActorID: actor.UserID})
	if _, err = svc.Settings(bctx, otherComm.ID); !errors.Is(err, ErrDenied) {
		t.Fatal("tenant admin boundary", err)
	}
	_, key2, err := svc.CreateKey(ctx, tc.CommunityID, "Second", []string{"assets.read"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Authenticate(t.Context(), key2, tc.CommunityID, "assets.read"); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Authenticate(t.Context(), key2, tc.CommunityID, "assets.read"); !errors.Is(err, ErrLimited) {
		t.Fatal("shared tenant limit", err)
	}
	now = now.Add(time.Minute)
	replacement, err := svc.Rotate(ctx, tc.CommunityID, k.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Authenticate(t.Context(), key, tc.CommunityID, "assets.read"); !errors.Is(err, ErrDenied) {
		t.Fatal("retired credential", err)
	}
	if _, err = svc.Authenticate(t.Context(), replacement, tc.CommunityID, "assets.read"); err != nil {
		t.Fatal(err)
	}
	t.Run("workflow_key_generation", func(t *testing.T) {
		s := New(pdb, database.DialectMySQL, ring)
		s.now = svc.now
		expires := now.Add(time.Minute)
		credential, token, err := s.CreateKey(ctx, tc.CommunityID, "Queued workflow", []string{"workflows.run"}, expires.Unix())
		if err != nil {
			t.Fatal(err)
		}
		original, err := s.Authenticate(t.Context(), token, tc.CommunityID, "workflows.run")
		if err != nil {
			t.Fatal(err)
		}
		var storedHash []byte
		if err := db.QueryRowContext(t.Context(), "SELECT token_hash FROM tenant_api_keys WHERE tenant_id=? AND id=?", tc.TenantID, credential.ID).Scan(&storedHash); err != nil {
			t.Fatal(err)
		}
		serialized, err := json.Marshal(original)
		if err != nil || len(original.Generation) != sha256.Size*2 || original.Generation == hex.EncodeToString(storedHash) ||
			bytes.Contains(serialized, []byte(original.Generation)) {
			t.Fatalf("workflow key generation is missing or exposed: %v", err)
		}
		assertCurrent := func(scope tenant.Context, who KeyPrincipal, at time.Time, want bool) {
			t.Helper()
			request := tenant.WithContext(t.Context(), scope)
			if err := pdb.Scoped().WithTenantTx(request, nil, func(tx *database.TenantTx) error {
				got, err := WorkflowKeyCurrent(request, tx.QueryRowContext, database.DialectMySQL,
					func() time.Time { return at }, scope, who.ID, who.Generation)
				if err == nil && got != want {
					t.Fatalf("key current = %t, want %t", got, want)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		assertCurrent(tc, original, now, true)
		assertCurrent(tc, original, expires, false)
		assertCurrent(tenant.Context{TenantID: other.ID, CommunityID: otherComm.ID, ActorID: tc.ActorID}, original, now, false)
		wrongCommunity := tc
		wrongCommunity.CommunityID = otherComm.ID
		assertCurrent(wrongCommunity, original, now, false)
		wrongActor := tc
		wrongActor.ActorID = database.NewUUIDv7Hex()
		assertCurrent(wrongActor, original, now, false)
		readOnly, err := s.Authenticate(t.Context(), replacement, tc.CommunityID, "assets.read")
		if err != nil {
			t.Fatal(err)
		}
		assertCurrent(tc, readOnly, now, false)

		rotated, err := s.Rotate(ctx, tc.CommunityID, credential.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		current, err := s.Authenticate(t.Context(), rotated, tc.CommunityID, "workflows.run")
		if err != nil || current.ID != original.ID || current.Generation == original.Generation {
			t.Fatalf("rotation did not change generation while preserving key ID: %v", err)
		}
		assertCurrent(tc, original, now, false)
		assertCurrent(tc, current, now, true)
		if err := s.Remove(ctx, tc.CommunityID, credential.ID, false); err != nil {
			t.Fatal(err)
		}
		assertCurrent(tc, current, now, false)
	})
	if _, _, err = svc.CreateHook(ctx, tc.CommunityID, "local", "chat.bound", "https://127.0.0.1/hook"); !errors.Is(err, ErrInvalid) {
		t.Fatal("private target", err)
	}
	h, signer, err := svc.CreateHook(ctx, tc.CommunityID, "Notify", "chat.bound", "https://hooks.example.org/receive?auth=synthetic")
	if err != nil {
		t.Fatal(err)
	}
	var endpoint, secret string
	if err = db.QueryRow("SELECT sealed_url,sealed_secret FROM outgoing_webhooks WHERE tenant_id=? AND id=?", tc.TenantID, h.ID).Scan(&endpoint, &secret); err != nil || strings.Contains(endpoint, "synthetic") || strings.Contains(secret, signer) {
		t.Fatal("sealed webhook", err)
	}
	asset, err := tenantstore.NewRepository(pdb).BindManagedChat(ctx, tc.CommunityID, -1002345678901, tenant.ChatTypeChannel, "Sensitive title", "")
	if err != nil {
		t.Fatal(err)
	}
	abort := errors.New("rollback")
	err = pdb.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := svc.ChatBound(ctx, tx, asset); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	if worked, err := svc.ProcessOne(t.Context()); worked || err != nil {
		t.Fatal("event survived rollback", worked, err)
	}
	for range 2 {
		if err = pdb.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error { return svc.ChatBound(ctx, tx, asset) }); err != nil {
			t.Fatal(err)
		}
	}
	var first string
	calls := 0
	svc.http = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var e Event
		if err := json.Unmarshal(body, &e); err != nil {
			t.Fatal(err)
		}
		if e.ID == "" || e.ID != r.Header.Get("X-Sakura-Event-ID") || e.Asset != asset.ID || e.Topic != "chat.bound" || bytes.Contains(body, []byte("Sensitive title")) {
			t.Fatal("event payload")
		}
		mac := hmac.New(sha256.New, []byte(signer))
		mac.Write([]byte(r.Header.Get("X-Sakura-Timestamp") + "."))
		mac.Write(body)
		if r.Header.Get("X-Sakura-Signature") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Fatal("signature")
		}
		status := http.StatusNoContent
		if calls == 0 {
			first = e.ID
			status = http.StatusServiceUnavailable
		} else if first != e.ID {
			t.Fatal("delivery id changed")
		}
		calls++
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	if worked, err := svc.ProcessOne(t.Context()); !worked || err != nil {
		t.Fatal(worked, err)
	}
	if worked, err := svc.ProcessOne(t.Context()); worked || err != nil {
		t.Fatal("backoff", worked, err)
	}
	now = now.Add(2 * time.Minute)
	if worked, err := svc.ProcessOne(t.Context()); !worked || err != nil {
		t.Fatal(worked, err)
	}
	view, err := svc.Settings(ctx, tc.CommunityID)
	if err != nil || len(view.Deliveries) != 1 || view.Deliveries[0].State != "delivered" || view.Deliveries[0].Attempts != 2 || calls != 2 {
		t.Fatal(view, err)
	}
	// A slow receiver holds its tenant's gate only. Another tenant can deliver
	// while the first receiver is still waiting for a response.
	if _, err = db.Exec("INSERT INTO tenant_members(tenant_id,user_id,role,status) VALUES(?,?,'tenant_owner','active')", other.ID, actor.UserID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = svc.CreateHook(bctx, otherComm.ID, "Fast", "chat.bound", "https://fast.example.org/receive"); err != nil {
		t.Fatal(err)
	}
	assetA, err := tenantstore.NewRepository(pdb).BindManagedChat(ctx, tc.CommunityID, -1002345678902, tenant.ChatTypeChannel, "A-2", "")
	if err != nil {
		t.Fatal(err)
	}
	assetB, err := tenantstore.NewRepository(pdb).BindManagedChat(bctx, otherComm.ID, -1002345678903, tenant.ChatTypeChannel, "B-1", "")
	if err != nil {
		t.Fatal(err)
	}
	publish := func(c context.Context, chat *tenant.ManagedChat) error {
		return pdb.Scoped().WithTenantTx(c, nil, func(tx *database.TenantTx) error { return svc.ChatBound(c, tx, chat) })
	}
	now = now.Add(time.Second)
	if err := publish(ctx, assetA); err != nil {
		t.Fatal(err)
	}
	active, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	svc.http = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "hooks.example.org" {
			close(active)
			select {
			case <-release:
			case <-time.After(4 * time.Second):
				return nil, errors.New("synthetic receiver timeout")
			}
		}
		return &http.Response{StatusCode: 204, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	go func() { _, err := svc.ProcessOne(t.Context()); finished <- err }()
	select {
	case <-active:
	case <-time.After(4 * time.Second):
		t.Fatal("slow receiver did not start")
	}
	if err := publish(bctx, assetB); err != nil {
		close(release)
		t.Fatal(err)
	}
	if worked, err := svc.ProcessOne(t.Context()); !worked || err != nil {
		close(release)
		t.Fatal("other tenant did not deliver independently", worked, err)
	}
	close(release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE tenants SET status='suspended' WHERE id=?", tc.TenantID); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Authenticate(context.Background(), replacement, tc.CommunityID, "assets.read"); !errors.Is(err, ErrDenied) {
		t.Fatal("tenant freeze", err)
	}
}
