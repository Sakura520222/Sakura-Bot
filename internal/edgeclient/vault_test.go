// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgeclient

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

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
