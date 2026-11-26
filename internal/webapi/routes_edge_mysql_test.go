// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"context"
	"crypto/ed25519"

	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/edgeclient"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type fixtureEdgeTelegram struct {
	reads    int
	expected int64
	after    func()
	logout   bool
}

const fixtureEdgeSession = "synthetic-edge-local-only-session"
const fixtureEdgeHash int64 = 77889988776655

func (f *fixtureEdgeTelegram) Login(ctx context.Context, expected int64, d userbotpool.Dialog) error {
	if expected != f.expected {
		return userbotpool.ErrMismatch
	}
	if err := d.Guard(ctx); err != nil {
		return err
	}
	return d.Accept(ctx, []byte(fixtureEdgeSession))
}
func (f *fixtureEdgeTelegram) Read(ctx context.Context, a userbotpool.Access, ch tenant.ManagedChat, peer userbotpool.Peer, j userbotpool.Job) (userbotpool.Page, []byte, error) {
	if e := a.Guard(ctx); e != nil {
		return userbotpool.Page{}, nil, e
	}
	if string(a.Session) != fixtureEdgeSession || a.Expected != f.expected || ch.TelegramChatID != -1001234567890 {
		return userbotpool.Page{}, nil, userbotpool.ErrProtected
	}
	f.reads++
	p := userbotpool.Peer{ID: 1234567890, Hash: fixtureEdgeHash}
	msg := int64(100)
	done := false
	if j.Offset > 0 {
		if peer != p || j.Offset != 100 {
			return userbotpool.Page{}, nil, userbotpool.ErrInput
		}
		msg = 99
		done = true
	}
	if f.after != nil {
		f.after()
	}
	return userbotpool.Page{Peer: p, Seen: 1, Offset: int(msg), Done: done, Items: []knowledgearchive.Mutation{{MessageID: msg, PublishedAt: time.Now().Add(-time.Hour).Unix(), ChangedAt: time.Now().Add(-time.Hour).Unix(), Text: "device-attested fixture"}}}, a.Session, nil
}
func (f *fixtureEdgeTelegram) Logout(_ context.Context, a userbotpool.Access) error {
	if string(a.Session) != fixtureEdgeSession {
		return userbotpool.ErrMismatch
	}
	f.logout = true
	return nil
}

type loseEdgeReply struct {
	next http.RoundTripper
	lose atomic.Bool
}

func (f *loseEdgeReply) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, e := f.next.RoundTrip(r)
	if e == nil && strings.HasSuffix(r.URL.Path, "/rotate") && resp.StatusCode == 200 && f.lose.CompareAndSwap(true, false) {
		resp.Body.Close()
		return nil, errors.New("synthetic lost acknowledgement")
	}
	return resp, e
}

func TestMySQLEdgeRelayHTTPSLifecycle(t *testing.T) {
	db := isolatedMySQLWikiStore(t).DB
	ctx := t.Context()
	runner, e := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if e != nil {
		t.Fatal(e)
	}
	runner.LockName = "edge-" + database.NewUUIDv7Hex()
	if _, e := runner.Apply(ctx, db); e != nil {
		t.Fatal(e)
	}
	if again, e := runner.Apply(ctx, db); e != nil || len(again.Applied) > 0 {
		t.Fatalf("migration reapplication %+v %v", again, e)
	}
	pdb := database.NewPlatformDB(db)
	ident := identity.NewService(pdb, database.DialectMySQL)
	repo := tenantstore.NewRepository(pdb)
	bill := billing.NewService(pdb, database.DialectMySQL)
	archive := knowledgearchive.NewStore(pdb.Scoped(), database.DialectMySQL).WithPauseHook(edgerelay.CancelOnPause)
	edge := edgerelay.New(pdb, database.DialectMySQL, bill, archive)
	var protected atomic.Bool
	bot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot123:fixture/getChat":
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"id": int64(-1001234567890), "type": "channel", "has_protected_content": protected.Load()}})
		case "/bot123:fixture/getChatMember":
			var req struct {
				User int64 `json:"user_id"`
			}
			if e := json.NewDecoder(r.Body).Decode(&req); e != nil {
				t.Error(e)
			}
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"status": "creator", "user": map[string]any{"id": req.User, "is_bot": req.User == 123, "first_name": "Fixture"}, "is_anonymous": false}})
		default:
			t.Errorf("unexpected Bot API path")
			w.WriteHeader(400)
		}
	}))
	defer bot.Close()
	s := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nTELEGRAM_BOT_TOKEN=123:fixture\n"), ControlPlane: true, EdgeRelay: edge, Billing: bill, Identity: ident, TenantRepo: repo, KnowledgeArchive: archive, DirectBotAPI: tg.NewDirectBotAPI(tg.WithDirectBaseURL(bot.URL)), Logger: webTestLogger()})
	var latestPage atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, edgerelay.Prefix) {
			raw, e := io.ReadAll(r.Body)
			if e != nil {
				t.Error(e)
			}
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(raw))
			if bytes.Contains(raw, []byte(fixtureEdgeSession)) || bytes.Contains(raw, []byte("77889988776655")) || bytes.Contains(raw, []byte("private-invite-local")) {
				t.Error("local credential reached cloud")
			}
			if strings.HasSuffix(r.URL.Path, "/page") {
				latestPage.Store(bytes.Clone(raw))
			}
		}
		s.ServeHTTP(w, r)
	}))
	defer server.Close()
	register := func(name string, tgid int64) (context.Context, string, string) {
		code := "PAIR-" + name
		if _, e := ident.CreateInviteCode(ctx, "", code, 1, time.Hour); e != nil {
			t.Fatal(e)
		}
		u, e := ident.RegisterWithInvite(ctx, code, name, name, "SyntheticStrongPass123", name, "en-US", "", "")
		if e != nil {
			t.Fatal(e)
		}
		if e := ident.LinkTelegram(ctx, u.SessionID, u.AccessToken, identity.TelegramOIDCProfile{TelegramID: tgid, Subject: "fixture-" + name}); e != nil {
			t.Fatal(e)
		}
		c := tenant.WithContext(ctx, tenant.Context{TenantID: u.Principal.TenantID, ActorID: u.Principal.UserID, Roles: u.Principal.Roles})
		com, e := repo.DefaultCommunityID(c)
		if e != nil {
			t.Fatal(e)
		}
		return c, u.AccessToken, com
	}
	a, token, com := register("alice", 1001)
	b, other, _ := register("bob", 1002)
	if _, e := edge.Pair(a, "fixture", 1, true); !errors.Is(e, billing.ErrEntitlementExceeded) {
		t.Fatalf("free plan: %v", e)
	}
	for _, c := range []context.Context{a, b} {
		if _, e := bill.UpsertSubscription(c, "pro", time.Now(), nil); e != nil {
			t.Fatal(e)
		}
	}
	request := func(cookie, method, path string, payload any, want int, out any) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		r, e := http.NewRequestWithContext(ctx, method, server.URL+path, bytes.NewReader(raw))
		if e != nil {
			t.Fatal(e)
		}
		r.Header.Set("Origin", server.URL)
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: cookie})
		resp, e := server.Client().Do(r)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		var env struct {
			Code string          `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		if e := json.NewDecoder(resp.Body).Decode(&env); e != nil {
			t.Fatal(e)
		}
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d/%s want %d", method, path, resp.StatusCode, env.Code, want)
		}
		if out != nil {
			if e := json.Unmarshal(env.Data, out); e != nil {
				t.Fatal(e)
			}
		}
	}
	const base = "/api/v1/telegram/edge-devices"
	var pair edgerelay.Pairing
	request(token, "POST", base, map[string]any{"name": "fixture device", "days": 7, "consent": true}, 200, &pair)
	dir := t.TempDir()
	path := filepath.Join(dir, "edge.enc")
	pw := []byte("synthetic-local-passphrase")
	v, e := edgeclient.OpenVault(ctx, path, pw, true)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { v.Close() }()
	transport := &loseEdgeReply{next: server.Client().Transport}
	hc := *server.Client()
	hc.Transport = transport
	wire, e := edgeclient.NewWire(server.URL, pair.Device.ID, &hc)
	if e != nil {
		t.Fatal(e)
	}
	info, e := wire.Pair(ctx, v, pair.Code)
	if e != nil || info.State != "claimed" {
		t.Fatalf("claim: %v", e)
	}
	pk := v.Profile.Key.Public().(ed25519.PublicKey)
	if _, e := edge.Claim(ctx, pair.Device.ID, edgerelay.Claim{Code: pair.Code, Public: pk, Proof: ed25519.Sign(v.Profile.Key, edgerelay.PairProof(pair.Device.ID, pair.Code, pk))}); !errors.Is(e, edgerelay.ErrAuth) {
		t.Fatalf("claim replay %v", e)
	}
	devicePath := base + "/" + pair.Device.ID
	request(other, "POST", devicePath+"/confirm", map[string]string{"fingerprint": edgerelay.Hash(pk)}, 409, nil)
	request(token, "POST", devicePath+"/confirm", map[string]string{"fingerprint": edgerelay.Hash(pk)}, 200, nil)
	proto := func(op string, raw []byte, key ed25519.PrivateKey, gen int64, stamp time.Time, reuse http.Header, want int) (json.RawMessage, http.Header) {
		t.Helper()
		path := edgerelay.Prefix + pair.Device.ID + "/" + op
		r, e := http.NewRequestWithContext(ctx, "POST", server.URL+path, bytes.NewReader(raw))
		if e != nil {
			t.Fatal(e)
		}
		if reuse == nil {
			if e := edgerelay.Sign(r.Header, path, gen, raw, key, stamp); e != nil {
				t.Fatal(e)
			}
		} else {
			r.Header = reuse.Clone()
		}
		r.Header.Set("Content-Type", "application/json")
		resp, e := hc.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		var env struct {
			Code string
			Data json.RawMessage
		}
		if e = json.NewDecoder(resp.Body).Decode(&env); e != nil {
			t.Fatal(e)
		}
		if resp.StatusCode != want {
			t.Fatalf("%s: %d/%s want %d", op, resp.StatusCode, env.Code, want)
		}
		return env.Data, r.Header
	}
	key := append(ed25519.PrivateKey(nil), v.Profile.Key...)
	_, nonce := proto("hello", []byte("{}"), key, 1, time.Now(), nil, 200)
	proto("hello", []byte("{}"), key, 1, time.Now(), nonce, 401)
	proto("hello", []byte("{}"), key, 1, time.Now().Add(-10*time.Minute), nil, 401)
	proto("poll", []byte("{}"), key, 1, time.Now(), nonce, 401)
	transport.lose.Store(true)
	if e = wire.Rotate(ctx, v); e == nil {
		t.Fatal("expected lost key-rotation reply")
	}
	v.Close()
	v, e = edgeclient.OpenVault(ctx, path, pw, false)
	if e != nil {
		t.Fatal(e)
	}
	if e = wire.Rotate(ctx, v); e != nil || v.Profile.Generation != 2 {
		t.Fatalf("recover rotation %v", e)
	}
	proto("hello", []byte("{}"), key, 1, time.Now(), nil, 401)
	fake := &fixtureEdgeTelegram{expected: 1001}
	agent := edgeclient.Agent{Wire: wire, Vault: v, Telegram: fake}
	if e := agent.Login(ctx, userbotpool.Dialog{}); e != nil {
		t.Fatal(e)
	}
	file, e := os.ReadFile(path)
	if e != nil || bytes.Contains(file, []byte(fixtureEdgeSession)) || bytes.Contains(file, v.Profile.Key) {
		t.Fatal("unencrypted local state")
	}
	chat, e := repo.BindManagedChat(a, com, -1001234567890, tenant.ChatTypeChannel, "Fixture", "fixture_channel")
	if e != nil {
		t.Fatal(e)
	}
	if _, e := archive.SetEnabled(a, *chat, true); e != nil {
		t.Fatal(e)
	}
	start := "/api/v1/communities/" + com + "/managed-chats/" + chat.ID + "/edge-history"
	input := map[string]any{"device_id": pair.Device.ID, "days": 3, "max_messages": 20, "consent": true}
	request(other, "POST", start, input, 403, nil)
	protected.Store(true)
	request(token, "POST", start, input, 403, nil)
	protected.Store(false)
	var job struct{ ID string }
	request(token, "POST", start, input, 200, &job)
	instance := database.NewUUIDv7Hex()
	if ok, e := agent.Step(ctx, instance); e != nil || !ok || fake.reads != 0 {
		t.Fatalf("local allowlist %v", e)
	}
	if e := agent.Allow(chat.TelegramChatID, 7, "https://t.me/+private-invite-local"); e != nil {
		t.Fatal(e)
	}
	request(token, "POST", start, input, 200, &job)
	localKey := v.Profile.Key
	poll := func(inst string) *edgerelay.Work {
		in, _ := json.Marshal(map[string]string{"instance": inst})
		raw, _ := proto("poll", in, localKey, 2, time.Now(), nil, 200)
		var result struct{ Work *edgerelay.Work }
		if e := json.Unmarshal(raw, &result); e != nil {
			t.Fatal(e)
		}
		return result.Work
	}
	old := poll(instance)
	if old == nil {
		t.Fatal("no initial lease")
	}
	otherInstance := database.NewUUIDv7Hex()
	if poll(otherInstance) != nil {
		t.Fatal("two simultaneous page leases")
	}
	if _, e = db.Exec(`UPDATE edge_relay_devices SET lease_until=0 WHERE id=?`, pair.Device.ID); e != nil {
		t.Fatal(e)
	}
	fresh := poll(otherInstance)
	if fresh == nil || fresh.Fence == old.Fence {
		t.Fatal("lease not reclaimed")
	}
	stale, _ := json.Marshal(edgerelay.Lease{Job: job.ID, Instance: instance, Fence: old.Fence})
	proto("guard", stale, localKey, 2, time.Now(), nil, 409)
	fake.after = func() { protected.Store(true) }
	if _, e := agent.Step(ctx, otherInstance); e == nil {
		t.Fatal("protection during read bypassed")
	}
	fake.after = nil
	protected.Store(false)
	var count int
	if e := db.QueryRow(`SELECT COUNT(*) FROM private_knowledge_sources WHERE managed_chat_id=?`, chat.ID).Scan(&count); e != nil || count != 0 {
		t.Fatal("rejected page entered archive")
	}
	request(token, "POST", start, input, 200, &job) // newly consented after the earlier job lost channel authorization
	if _, e := agent.Step(ctx, otherInstance); e != nil {
		t.Fatal(e)
	}
	acceptedPage, _ := latestPage.Load().([]byte)
	if len(acceptedPage) == 0 {
		t.Fatal("no signed Edge page")
	}
	proto("page", acceptedPage, localKey, 2, time.Now(), nil, 200) // fresh request nonce, identical acknowledged page
	if _, e = db.Exec(`UPDATE edge_relay_devices SET next_ms=0 WHERE id=?`, pair.Device.ID); e != nil {
		t.Fatal(e)
	}
	if _, e := agent.Step(ctx, otherInstance); e != nil {
		t.Fatal(e)
	}
	jobs, e := edge.Jobs(a, pair.Device.ID)
	if e != nil || len(jobs) < 2 || jobs[0].Saved != 2 || jobs[0].State != "completed" {
		t.Fatalf("jobs %+v %v", jobs, e)
	}
	if e := db.QueryRow(`SELECT COUNT(*) FROM edge_source_origins WHERE device_id=?`, pair.Device.ID).Scan(&count); e != nil || count != 2 {
		t.Fatal("missing private revision origins")
	}
	if _, e = db.Exec(`UPDATE edge_relay_devices SET expires_ms=0 WHERE id=?`, pair.Device.ID); e != nil {
		t.Fatal(e)
	}
	proto("hello", []byte("{}"), localKey, 2, time.Now(), nil, 401)
	if _, e = db.Exec(`UPDATE edge_relay_devices SET expires_ms=? WHERE id=?`, time.Now().Add(time.Hour).UnixMilli(), pair.Device.ID); e != nil {
		t.Fatal(e)
	}
	request(other, "DELETE", devicePath, nil, 403, nil)
	request(token, "DELETE", devicePath, nil, 200, nil)
	proto("hello", []byte("{}"), localKey, 2, time.Now(), nil, 401)
	if e := agent.Unlink(ctx); !errors.Is(e, edgeclient.ErrLocalUnlinked) || !fake.logout {
		t.Fatalf("local logout %v", e)
	}
	if _, e := os.Stat(path); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("local encrypted state retained")
	}
}
