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
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/storage"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type fixtureEdgeTelegram struct {
	reads        int
	forwardReads int
	mediaReads   int
	expected     int64
	after        func()
	logout       bool
	watch        chan func(map[int64]int64)
	liveChange   atomic.Bool
}

const fixtureEdgeSession = "synthetic-edge-local-only-session"
const fixtureEdgeHash int64 = 77889988776655
const fixtureEdgePublicID int64 = -1005678901234
const fixtureEdgeAttachment = "synthetic attachment bytes"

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

func (f *fixtureEdgeTelegram) edgeForwardPeer(ctx context.Context, a userbotpool.Access, rule distribution.Rule, peer userbotpool.Peer) (userbotpool.Peer, error) {
	if err := a.Guard(ctx); err != nil {
		return userbotpool.Peer{}, err
	}
	expected := userbotpool.Peer{ID: 5678901234, Hash: fixtureEdgeHash}
	if a.Expected != f.expected || string(a.Session) != fixtureEdgeSession || rule.SourceChat != fixtureEdgePublicID ||
		(peer != (userbotpool.Peer{}) && peer != expected) {
		return userbotpool.Peer{}, userbotpool.ErrMismatch
	}
	return expected, nil
}

func (f *fixtureEdgeTelegram) ReadEdgeSource(ctx context.Context, a userbotpool.Access, w distribution.ReconciliationWork, peer userbotpool.Peer, ids []int64) (userbotpool.EdgeSourcePage, error) {
	peer, err := f.edgeForwardPeer(ctx, a, w.Rule, peer)
	if err != nil {
		return userbotpool.EdgeSourcePage{}, err
	}
	f.forwardReads++
	result := distribution.ReconciliationResult{State: distribution.ReconciliationBackfill, Delay: time.Second}
	switch {
	case w.PTS == 0 && w.Backfill.PTS == 0:
		result.Anchor = &mtproto.ChannelHistoryAnchor{PTS: 500, TopMessageID: 102}
		result.StartAfterID = 100
	case w.Backfill.PTS != 0 && w.Backfill.Mappings && len(ids) == 0:
		result.Backfill = &distribution.BackfillPage{}
	case w.Backfill.PTS != 0:
		if len(ids) != 2 || ids[0] != 102 || ids[1] != 101 {
			return userbotpool.EdgeSourcePage{}, userbotpool.ErrInput
		}
		result.Delay = 30 * time.Second
		result.Backfill = &distribution.BackfillPage{IDs: ids, SnapshotPTS: 500}
		result.Changes = []distribution.ReconciliationChange{
			{Content: distribution.Content{ID: 102, Published: w.Rule.Since, Changed: w.Rule.Since, SourcePTS: 500,
				Kind: "photo", Text: "original caption", Media: distribution.Media{Unique: "edge-photo-102"}}},
			{Content: distribution.Content{ID: 101, Published: w.Rule.Since, Changed: w.Rule.Since, SourcePTS: 500,
				Kind: "text", Text: "original text"}},
		}
	case w.PTS == 500:
		result = distribution.ReconciliationResult{State: distribution.ReconciliationCurrent, PTS: 501,
			Changes: []distribution.ReconciliationChange{
				{Content: distribution.Content{ID: 101, Published: w.Rule.Since, Changed: w.Rule.Since + 1, SourcePTS: 501, Edited: true,
					Kind: "text", Text: "edited text"}},
				{Content: distribution.Content{ID: 102}, Deleted: true},
			}}
	case w.PTS == 501 && f.liveChange.Load():
		result = distribution.ReconciliationResult{State: distribution.ReconciliationCurrent, PTS: 502,
			Changes: []distribution.ReconciliationChange{
				{Content: distribution.Content{ID: 101, Published: w.Rule.Since, Changed: w.Rule.Since + 2, SourcePTS: 502, Edited: true,
					Kind: "text", Text: "live edit"}},
			}}
	default:
		result = distribution.ReconciliationResult{State: distribution.ReconciliationCurrent, PTS: w.PTS, Delay: time.Minute}
	}
	return userbotpool.EdgeSourcePage{Result: result, Peer: peer, Session: a.Session}, nil
}

func (f *fixtureEdgeTelegram) ReadEdgeMedia(ctx context.Context, a userbotpool.Access, w distribution.ExternalMediaWork, peer userbotpool.Peer) (userbotpool.EdgeMediaPage, error) {
	peer, err := f.edgeForwardPeer(ctx, a, w.Rule, peer)
	if err != nil {
		return userbotpool.EdgeMediaPage{}, err
	}
	if w.Mapping.SourceID != 102 || w.Mapping.Desired.Kind != "photo" || w.Mapping.Desired.Media.Unique != "edge-photo-102" {
		return userbotpool.EdgeMediaPage{}, userbotpool.ErrInput
	}
	f.mediaReads++
	return userbotpool.EdgeMediaPage{Data: []byte(fixtureEdgeAttachment), Name: "test.jpg", Peer: peer, Session: a.Session}, nil
}

func (f *fixtureEdgeTelegram) RunForwardingUpdates(ctx context.Context, a userbotpool.Access, rules []string, wake func(map[int64]int64), run func(context.Context, userbotpool.Transport) error) ([]byte, error) {
	if len(rules) != 1 || a.Expected != f.expected {
		return nil, userbotpool.ErrInput
	}
	if err := a.Guard(ctx); err != nil {
		return nil, err
	}
	select {
	case f.watch <- wake:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return a.Session, run(ctx, f)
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
	dist := distribution.New(pdb, database.DialectMySQL, bill.AdmitForwardingRule)
	files, e := storage.NewLocalFSStorage(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	assets := mediaassets.New(db, database.DialectMySQL, files, "local", bill)
	var protected, verificationUnavailable atomic.Bool
	bot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot123:fixture/getChat":
			if verificationUnavailable.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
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
	s := New(Deps{Config: newTestConfigWithEnv(t, "SAKURA_DEPLOY_MODE=saas\nTELEGRAM_BOT_TOKEN=123:fixture\n"), ControlPlane: true, EdgeRelay: edge, Billing: bill, Identity: ident, TenantRepo: repo, KnowledgeArchive: archive, DirectBotAPI: tg.NewDirectBotAPI(tg.WithDirectBaseURL(bot.URL)), Logger: webTestLogger(),
		Distribution: dist, MediaAssets: assets,
		ResolveDistributionSource: func(_ context.Context, name string) (distribution.ExternalSource, error) {
			if name != "public_fixture" {
				return distribution.ExternalSource{}, distribution.ErrMissing
			}
			return distribution.ExternalSource{ChatID: fixtureEdgePublicID, Username: name}, nil
		},
		CheckDistributionTarget: func(_ context.Context, chatID int64) error {
			if chatID != -1001234567890 {
				return distribution.ErrMissing
			}
			return nil
		},
	})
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
	input["days"] = 7
	request(token, "POST", start, input, 200, &job)
	delay := 2 * edgerelay.ClockSkew
	if _, e = db.ExecContext(ctx, `UPDATE edge_history_jobs SET created_ms=created_ms-?,since_sec=since_sec-?,expires_ms=expires_ms-? WHERE id=?`,
		delay.Milliseconds(), int64(delay/time.Second), delay.Milliseconds(), job.ID); e != nil {
		t.Fatal(e)
	}
	localKey := v.Profile.Key
	poll := func(inst string) *edgerelay.Work {
		in, _ := json.Marshal(map[string]string{"instance": inst})
		raw, _ := proto("poll", in, localKey, 2, time.Now(), nil, 200)
		if bytes.Contains(raw, []byte(`"created_ms"`)) {
			t.Fatal("legacy poll received an unknown history creation field")
		}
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
	assertVerificationDeferred := func() {
		t.Helper()
		var state, fence string
		var attempts, offset, until, next, now int64
		if e := db.QueryRow(`SELECT j.state,j.attempts,j.offset_id,d.lease_until,d.fence,d.next_ms,
			CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED)
			FROM edge_history_jobs j JOIN edge_relay_devices d ON d.tenant_id=j.tenant_id AND d.id=j.device_id
			WHERE j.id=? AND d.id=?`, job.ID, pair.Device.ID).Scan(&state, &attempts, &offset, &until, &fence, &next, &now); e != nil {
			t.Fatal(e)
		}
		if state != "queued" || attempts != 0 || offset != 0 || until != 0 || fence != "" || next <= now {
			t.Fatalf("temporary verification outage spent the attempt or broke lease cooldown: %s %d %d %d %q %d", state, attempts, offset, until, fence, next)
		}
		if _, e := db.Exec(`UPDATE edge_relay_devices SET next_ms=0 WHERE id=?`, pair.Device.ID); e != nil {
			t.Fatal(e)
		}
	}
	verificationUnavailable.Store(true)
	pollAgain, _ := json.Marshal(map[string]string{"instance": otherInstance})
	proto("poll", pollAgain, localKey, 2, time.Now(), nil, 503)
	assertVerificationDeferred()
	verificationUnavailable.Store(false)
	fake.after = func() { verificationUnavailable.Store(true) }
	var verifyErr *edgeclient.APIError
	if worked, e := agent.Step(ctx, otherInstance); !worked || !errors.As(e, &verifyErr) || verifyErr.Status != 503 {
		t.Fatalf("expected the report verification outage to remain retryable: %v %v", worked, e)
	}
	assertVerificationDeferred()
	fake.after = nil
	verificationUnavailable.Store(false)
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
	// Exercise a forwarding rule while the same device is still authorized.
	{
		endpoint := "/api/v1/communities/" + com + "/forwarding/rules"
		var avail struct {
			Edge   bool `json:"external_edge_ready"`
			Hosted bool `json:"external_source_ready"`
		}
		request(token, "GET", endpoint, nil, 200, &avail)
		if !avail.Edge || avail.Hosted {
			t.Fatalf("collector capabilities %+v", avail)
		}
		input := map[string]any{"external_source": map[string]string{"username": "@public_fixture", "edge_device_id": pair.Device.ID},
			"target_asset": chat.ID, "mode": "native", "delete_policy": "mark", "sync_edits": true, "enabled": true}
		request(token, "POST", endpoint, input, 400, nil)
		input["mode"] = "copy"
		var rule distribution.Rule
		request(token, "POST", endpoint, input, 201, &rule)
		if rule.External == nil || rule.External.Edge != pair.Device.ID || rule.External.ChatID != fixtureEdgePublicID {
			t.Fatalf("stored source %+v", rule.External)
		}
		tid, err := tenant.RequireTenantID(a)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE edge_relay_devices SET next_ms=0 WHERE tenant_id=? AND id=?`, tid, pair.Device.ID); err != nil {
			t.Fatal(err)
		}
		due := func() {
			t.Helper()
			if _, err := db.Exec(`UPDATE forward_reconciliation SET due_at=0,earliest_at=0 WHERE tenant_id=? AND rule_id=? AND side='source'`, tid, rule.ID); err != nil {
				t.Fatal(err)
			}
		}
		step := func() {
			t.Helper()
			if ok, err := agent.Step(ctx, otherInstance); err != nil || !ok {
				t.Fatalf("collection step returned %v, %v", ok, err)
			}
		}
		mappings := func() map[int64]distribution.Mapping {
			t.Helper()
			items, e := dist.Mappings(a, com, rule.ID)
			if e != nil {
				t.Fatal(e)
			}
			byID := make(map[int64]distribution.Mapping, len(items))
			for _, item := range items {
				byID[item.SourceID] = item
			}
			return byID
		}
		step()
		if fake.forwardReads != 0 || len(mappings()) != 0 {
			t.Fatal("source without local consent entered the forwarding queue")
		}
		if err := agent.Allow(fixtureEdgePublicID, 1, ""); err != nil {
			t.Fatal(err)
		}
		due()
		step() // Establish the history anchor.
		due()
		step() // Read the exact assigned page.
		items := mappings()
		if len(items) != 2 || items[101].Desired.Text != "original text" || !items[102].MediaPending {
			t.Fatal("initial records did not reach the correct forwarding queue")
		}
		step() // The next source page is delayed, so the attachment can be collected.
		m := mappings()[102]
		if m.MediaPending || m.MediaAsset == "" || fake.mediaReads != 1 {
			t.Fatal("media mapping did not receive private attachment")
		}
		asset, err := assets.ForwardingAsset(a, com, m.MediaAsset)
		if err != nil {
			t.Fatal(err)
		}
		body, err := assets.ReadForwarding(a, asset)
		if err != nil || string(body) != fixtureEdgeAttachment {
			t.Fatalf("attachment readback %v", err)
		}
		if _, err := assets.ForwardingAsset(b, com, m.MediaAsset); !errors.Is(err, mediaassets.ErrNotFound) {
			t.Fatalf("object visible outside its tenant: %v", err)
		}
		due()
		step() // Recheck the mapped IDs at the same history anchor.
		due()
		step() // Complete history and commit the anchor PTS.
		due()
		step() // Read a later edit using the saved PTS and peer.
		if m := mappings()[101]; m.SourcePTS != 501 || m.Desired.Text != "edited text" {
			t.Fatalf("edited text or source cursor lost: pts=%d text=%q", m.SourcePTS, m.Desired.Text)
		}
		if m := mappings()[102]; !m.Deleted || m.MediaPending {
			t.Fatal("source removal did not stop the pending delivery")
		}

		fake.watch = make(chan func(map[int64]int64), 1)
		live, stop := context.WithCancel(ctx)
		defer stop()
		finished := make(chan error, 1)
		go func() { finished <- agent.Run(live, false) }()
		var wake func(map[int64]int64)
		select {
		case wake = <-fake.watch:
		case <-time.After(6 * time.Second):
			t.Fatal("the relay did not start watching its authorized channel")
		}
		current := func() (int64, int64) {
			t.Helper()
			var pts, due int64
			err := db.QueryRow(`SELECT pts,due_at FROM forward_reconciliation WHERE tenant_id=? AND rule_id=? AND side='source'`, tid, rule.ID).Scan(&pts, &due)
			if err != nil {
				t.Fatal(err)
			}
			return pts, due
		}
		awaitState := func(want func(int64, int64) bool) {
			t.Helper()
			deadline := time.Now().Add(6 * time.Second)
			for time.Now().Before(deadline) {
				if want(current()) {
					return
				}
				time.Sleep(40 * time.Millisecond)
			}
			pts, due := current()
			t.Fatalf("channel cursor did not reach the expected state: pts=%d due=%d", pts, due)
		}
		awaitState(func(pts, due int64) bool {
			return pts == 501 && due > time.Now().Add(10*time.Second).UnixMilli()
		})
		fake.liveChange.Store(true)
		wake(map[int64]int64{fixtureEdgePublicID: 502, -1005678901235: 900})
		awaitState(func(pts, _ int64) bool { return pts == 502 })
		stop()
		select {
		case err := <-finished:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("the relay did not stop")
		}
		if m := mappings()[101]; m.Desired.Text != "live edit" {
			t.Fatal("the signed socket hint did not trigger collection of the edit")
		}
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
