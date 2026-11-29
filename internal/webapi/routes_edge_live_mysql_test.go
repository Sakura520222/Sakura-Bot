// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/edgeclient"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
)

// This acceptance test needs an isolated MySQL instance and the tester's active
// participation. It reads only the configured public source and never runs a
// Telegram sender. The QR and vault are restricted to the local device.
func TestMySQLEdgeRelayLivePublicSource(t *testing.T) {
	qrDir := os.Getenv("SAKURA_TEST_EDGE_QR_DIR")
	if qrDir == "" {
		t.Skip("interactive Edge Relay acceptance is not enabled")
	}
	if !filepath.IsAbs(qrDir) {
		t.Fatal("the QR directory must be an absolute, private path")
	}
	info, err := os.Lstat(qrDir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		t.Fatal("create the QR directory with permissions 0700")
	}
	account, accountErr := strconv.ParseInt(os.Getenv("SAKURA_TEST_EDGE_ACCOUNT"), 10, 64)
	source, sourceErr := strconv.ParseInt(os.Getenv("SAKURA_TEST_EDGE_SOURCE_ID"), 10, 64)
	appID, appErr := strconv.Atoi(os.Getenv("TELEGRAM_API_ID"))
	appHash := os.Getenv("TELEGRAM_API_HASH")
	handle := strings.TrimPrefix(os.Getenv("SAKURA_TEST_EDGE_SOURCE"), "@")
	if accountErr != nil || account <= 0 || sourceErr != nil || source >= -1_000_000_000_000 || appErr != nil ||
		appID <= 0 || appHash == "" || handle == "" {
		t.Fatal("configure the expected Telegram test account, application and public source")
	}

	db := isolatedMySQLWikiStore(t).DB
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = "edge-live-" + database.NewUUIDv7Hex()
	if _, err = runner.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	pdb := database.NewPlatformDB(db)
	ident := identity.NewService(pdb, database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	bill := billing.NewService(pdb, database.DialectMySQL)
	dist := distribution.New(pdb, database.DialectMySQL, bill.AdmitForwardingRule)
	edge := edgerelay.New(pdb, database.DialectMySQL, bill, nil)
	code := "EDGE-LIVE-" + database.NewUUIDv7Hex()
	if _, err = ident.CreateInviteCode(ctx, "", code, 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	owner, err := ident.RegisterWithInvite(ctx, code, "edge-live", "edge-live", "IsolatedTestOnly123", "edge-live", "en-US", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = ident.LinkTelegram(ctx, owner.SessionID, owner.AccessToken, identity.TelegramOIDCProfile{
		TelegramID: account, Subject: "edge-live-test",
	}); err != nil {
		t.Fatal(err)
	}
	tid := owner.Principal.TenantID
	tc := tenant.WithContext(ctx, tenant.Context{TenantID: tid, ActorID: owner.Principal.UserID, Roles: owner.Principal.Roles})
	community, err := repo.DefaultCommunityID(tc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = bill.UpsertSubscription(tc, "pro", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	const target = int64(-1001234567890)
	if source == target {
		t.Fatal("the public source must differ from the isolated destination")
	}
	asset, err := repo.BindManagedChat(tc, community, target, tenant.ChatTypeChannel, "Isolated destination", "")
	if err != nil {
		t.Fatal(err)
	}
	s := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nTELEGRAM_BOT_TOKEN=123:fixture\n"),
		ControlPlane: true, EdgeRelay: edge, Billing: bill, Identity: ident, TenantRepo: repo, Distribution: dist, Logger: webTestLogger(),
		ResolveDistributionSource: func(_ context.Context, name string) (distribution.ExternalSource, error) {
			if !strings.EqualFold(name, handle) {
				return distribution.ExternalSource{}, distribution.ErrMissing
			}
			return distribution.ExternalSource{ChatID: source, Username: handle}, nil
		},
		CheckDistributionTarget: func(_ context.Context, chat int64) error {
			if chat != target {
				return distribution.ErrMissing
			}
			return nil
		},
	})
	server := httptest.NewTLSServer(s)
	defer server.Close()
	pair, err := edge.Pair(tc, "Live acceptance relay", 1, true)
	if err != nil {
		t.Fatal(err)
	}
	pw := make([]byte, 32)
	if _, err = rand.Read(pw); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(t.TempDir(), "edge.enc")
	vault, err := edgeclient.OpenVault(ctx, state, pw, true)
	clear(pw)
	if err != nil {
		t.Fatal(err)
	}
	defer vault.Close()
	wire, err := edgeclient.NewWire(server.URL, pair.Device.ID, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := wire.Pair(ctx, vault, pair.Code); err != nil || claimed.State != "claimed" || claimed.TelegramID != account {
		t.Fatalf("device claim state: %s, %v", claimed.State, err)
	}
	if err = edge.Confirm(tc, pair.Device.ID, edgerelay.Hash(vault.Profile.Key.Public().(ed25519.PublicKey))); err != nil {
		t.Fatal(err)
	}
	agent := edgeclient.Agent{Wire: wire, Vault: vault, Telegram: userbotpool.Telegram{AppID: appID, AppHash: appHash}}
	t.Log("signed TLS device pairing and fingerprint confirmation passed")
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := agent.Unlink(cleanup); err != nil {
			t.Errorf("relay unlink or Telegram session revocation failed: %v", err)
		}
	}()
	qrPath := filepath.Join(qrDir, "telegram-login.png")
	defer os.Remove(qrPath)
	defer os.Remove(qrPath + ".next")
	auth, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err = agent.Login(auth, userbotpool.Dialog{
		ShowQR: func(_ context.Context, png []byte, expires time.Time) error {
			pending := qrPath + ".next"
			if err := os.WriteFile(pending, png, 0600); err != nil {
				return err
			}
			if err := os.Rename(pending, qrPath); err != nil {
				return err
			}
			t.Logf("Telegram account authorization QR expires at %s", expires.UTC().Format(time.RFC3339))
			return nil
		},
		SRP: func(ctx context.Context, params userbotpool.SRPParameters) (userbotpool.Proof, error) {
			_ = os.Remove(qrPath)
			t.Log("waiting for the test account's locally computed Telegram SRP proof")
			return waitForEdgeLiveSRPProof(ctx, qrDir, params)
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(qrPath)
	if len(vault.Profile.Session) == 0 {
		t.Fatal("no local Telegram session")
	}
	rawVault, err := os.ReadFile(state)
	if err != nil || bytes.Contains(rawVault, vault.Profile.Session) {
		t.Fatal("the Telegram session was not encrypted in the device vault")
	}
	t.Log("the Telegram account was verified and its session encrypted locally")
	if err = agent.Allow(source, 30, ""); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{
		"external_source": map[string]string{"username": "@" + handle, "edge_device_id": pair.Device.ID},
		"target_asset":    asset.ID, "mode": "copy", "delete_policy": "mark", "sync_edits": true, "enabled": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		server.URL+"/api/v1/communities/"+community+"/forwarding/rules", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Origin", server.URL)
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: owner.AccessToken})
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var env struct {
		Code string            `json:"code"`
		Data distribution.Rule `json:"data"`
	}
	if err = json.NewDecoder(response.Body).Decode(&env); err != nil || response.StatusCode != http.StatusCreated {
		t.Fatalf("authorized forwarding rule: HTTP %d/%s, %v", response.StatusCode, env.Code, err)
	}
	rule := env.Data
	// The disposable rule represents an existing, authorized subscription.
	// Reading pre-existing public posts avoids publishing any Telegram content.
	if _, err = db.ExecContext(ctx, `UPDATE forwarding_rules SET enabled_since=? WHERE tenant_id=? AND id=?`,
		time.Now().Add(-29*24*time.Hour).Unix(), tid, rule.ID); err != nil {
		t.Fatal(err)
	}
	instance := database.NewUUIDv7Hex()
	for range 5 {
		if _, err = db.ExecContext(ctx, `UPDATE forward_reconciliation SET due_at=0,earliest_at=0 WHERE tenant_id=? AND rule_id=? AND side='source'`,
			tid, rule.ID); err != nil {
			t.Fatal(err)
		}
		if progressed, err := agent.Step(ctx, instance); err != nil || !progressed {
			t.Fatalf("real source collection did not progress: %t, %v", progressed, err)
		}
		items, err := dist.Mappings(tc, community, rule.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.SourceID > 0 && strings.TrimSpace(item.Desired.Text) != "" {
				t.Log("real Telegram content reached the signed tenant forwarding queue")
				return
			}
		}
	}
	t.Fatal("no real, nonempty public-channel content reached the edge forwarding rule")
}

// Only Telegram's public challenge and a nonce-bound SRP proof are exchanged.
// The proof is computed on the tester's own device.
func waitForEdgeLiveSRPProof(ctx context.Context, dir string, params userbotpool.SRPParameters) (userbotpool.Proof, error) {
	challengePath := filepath.Join(dir, "telegram-srp.json")
	proofPath := filepath.Join(dir, "telegram-proof.json")
	nonce := database.NewUUIDv7Hex()
	challenge, err := json.Marshal(userbotpool.Prompt{Kind: "srp", Nonce: nonce, SRP: &params})
	if err != nil {
		return userbotpool.Proof{}, err
	}
	defer os.Remove(challengePath)
	defer os.Remove(challengePath + ".next")
	defer os.Remove(proofPath)
	if err := os.WriteFile(challengePath+".next", challenge, 0600); err != nil {
		return userbotpool.Proof{}, err
	}
	if err := os.Rename(challengePath+".next", challengePath); err != nil {
		return userbotpool.Proof{}, err
	}
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		raw, err := os.ReadFile(proofPath)
		if err == nil {
			var proof userbotpool.Proof
			_ = os.Remove(proofPath)
			if len(raw) > 2048 || json.Unmarshal(raw, &proof) != nil ||
				len(proof.A) != 256 || len(proof.M1) != 32 {
				return userbotpool.Proof{}, errors.New("invalid locally computed Telegram SRP proof")
			}
			if proof.Nonce == nonce {
				return proof, nil
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return userbotpool.Proof{}, err
		}
		select {
		case <-ctx.Done():
			return userbotpool.Proof{}, ctx.Err()
		case <-ticker.C:
		}
	}
}
