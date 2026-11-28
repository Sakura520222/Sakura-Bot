// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgeclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestPackagedEdgeRelayUpdatesEncryptedState(t *testing.T) {
	program := os.Getenv("SAKURA_TEST_EDGE_EXECUTABLE")
	if program == "" {
		t.Skip("requires the native Edge Relay executable from the release package")
	}
	if !filepath.IsAbs(program) {
		t.Fatal("the packaged Edge Relay executable must have an absolute path")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dir := filepath.Join(t.TempDir(), "device scope")
	state := filepath.Join(dir, "relay.enc")
	password := []byte("synthetic-packaged-edge-passphrase")
	vault, err := OpenVault(ctx, state, password, true)
	if err != nil {
		t.Fatal(err)
	}
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		vault.Close()
		t.Fatal(err)
	}
	const removeChannel int64 = -1001234567890
	const keepChannel int64 = -1000987654321
	const device = "00000000000070008000000000000001"
	vault.Profile = Profile{
		Origin: "https://console.example.invalid", Device: device, Generation: 1, Key: key,
		Session: []byte("synthetic-device-session"),
		Allowed: map[int64]Access{removeChannel: {MaxDays: 10}, keepChannel: {MaxDays: 30}},
	}
	err = vault.Save()
	vault.Close()
	if err != nil {
		t.Fatal(err)
	}
	passFile := filepath.Join(dir, "fixture passphrase.txt")
	if err := os.WriteFile(passFile, password, 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, program, "edge", "deny", "--state", state,
		"--passphrase-file", passFile, "--channel="+strconv.FormatInt(removeChannel, 10))
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("packaged CLI rejected a valid encrypted state: %v, %s", err, output)
	}
	reopened, err := OpenVault(ctx, state, password, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, kept := reopened.Profile.Allowed[removeChannel]; kept || reopened.Profile.Allowed[keepChannel].MaxDays != 30 ||
		reopened.Profile.Device != device || len(reopened.Profile.Key) != ed25519.PrivateKeySize ||
		!bytes.Equal(reopened.Profile.Key.Public().(ed25519.PublicKey), public) || string(reopened.Profile.Session) != "synthetic-device-session" {
		t.Fatal("the CLI did not persist the single channel removal while preserving device authorization")
	}
}

func TestEncryptedDeviceFileAndFixedOrigin(t *testing.T) {
	ctx := t.Context()
	p := filepath.Join(t.TempDir(), "local.enc")
	pw := []byte("synthetic-vault-passphrase")
	v, e := OpenVault(ctx, p, pw, true)
	if e != nil {
		t.Fatal(e)
	}
	_, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	v.Profile.Key = key
	v.Profile.Generation = 1
	v.Profile.Session = []byte("synthetic-local-telegram-authorization")
	if e := v.Save(); e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(p)
	if e != nil || bytes.Contains(raw, key) || bytes.Contains(raw, v.Profile.Session) {
		t.Fatal("raw credentials present")
	}
	v.Close()
	if bad, e := OpenVault(ctx, p, []byte("incorrect-passphrase"), false); e == nil {
		bad.Close()
		t.Fatal("wrong passphrase opened vault")
	}
	v, e = OpenVault(ctx, p, pw, false)
	if e != nil {
		t.Fatal(e)
	}
	defer v.Close()
	if string(v.Profile.Session) != "synthetic-local-telegram-authorization" {
		t.Fatal("local session did not persist")
	}
	var foreign atomic.Bool
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { foreign.Store(true) }))
	defer target.Close()
	first := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer first.Close()
	w, e := NewWire(first.URL, "00000000000070008000000000000001", first.Client())
	if e != nil {
		t.Fatal(e)
	}
	e = w.call(ctx, "hello", struct{}{}, nil, v.Profile.Key, 1)
	var api *APIError
	if !errors.As(e, &api) || api.Status != 307 || foreign.Load() {
		t.Fatal("outbound redirect followed")
	}
	if e := w.call(ctx, "exec", struct{}{}, nil, v.Profile.Key, 1); e == nil {
		t.Fatal("unknown operation accepted")
	}
	for _, u := range []string{"http://example.test", "https://example.test/path", "https://name@example.test", "https://example.test?dst=other"} {
		if _, e := Origin(u); e == nil {
			t.Fatal("non-origin accepted")
		}
	}
}
