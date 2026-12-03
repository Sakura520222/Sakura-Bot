// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"github.com/go-sql-driver/mysql"
)

type hostedHTTPLoginTransport struct {
	userbotpool.Transport
	login func(context.Context, int64, userbotpool.Dialog) error
}

func (f hostedHTTPLoginTransport) Login(ctx context.Context, expected int64, dialog userbotpool.Dialog) error {
	return f.login(ctx, expected, dialog)
}

func TestMySQLHostedUserBotAcrossControlPlanes(t *testing.T) {
	ctx := t.Context()
	raw := isolatedMySQLWikiStore(t).DB
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	must(err)
	runner.LockName = "userbot-http-" + database.NewUUIDv7Hex()
	_, err = runner.Apply(ctx, raw)
	must(err)
	dsn, err := mysql.ParseDSN(os.Getenv("MYSQL_TEST_DSN"))
	must(err)
	must(raw.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&dsn.DBName))
	pdb := database.NewPlatformDB(raw)
	ident := identity.NewService(pdb, database.DialectMySQL)
	_, err = ident.CreateInviteCode(ctx, "", "USERBOT-HTTP-01", 1, time.Hour)
	must(err)
	first, err := ident.RegisterWithInvite(ctx, "USERBOT-HTTP-01", "userbot_http", "Fixture", "SyntheticUserBot!2026", "UserBot HTTP", "en-US", "192.0.2.1", "fixture")
	must(err)
	const telegramID = 42420001
	must(ident.LinkTelegram(ctx, first.SessionID, first.AccessToken, identity.TelegramOIDCProfile{TelegramID: telegramID, Subject: "userbot-http"}))
	issue := func() *identity.SessionTokens {
		t.Helper()
		current, err := ident.IssueSessionForPrincipal(ctx, first.Principal, "192.0.2.2", "fixture")
		must(err)
		return current
	}
	second := issue()
	owner := tenant.WithContext(ctx, tenant.Context{TenantID: first.Principal.TenantID, ActorID: first.Principal.UserID, Roles: first.Principal.Roles})
	_, err = billing.NewService(pdb, database.DialectMySQL).UpsertSubscription(owner, "pro", time.Now(), nil)
	must(err)
	const env = "SAKURA_DEPLOY_MODE=saas\nSAKURA_HOSTED_USERBOTS=true\nSAKURA_MASTER_KEK=v1:synthetic-userbot-test-key-value\n"
	control := func() *httptest.Server {
		t.Helper()
		cfg := newTestConfigWithEnv(t, env)
		poolDB, err := sql.Open("mysql", dsn.FormatDSN())
		must(err)
		t.Cleanup(func() { _ = poolDB.Close() })
		manager := &db.Manager{DB: poolDB}
		pool, err := userbotpool.Open(cfg, manager.PlatformDB(), database.DialectMySQL)
		must(err)
		if pool == nil {
			t.Fatal("hosted UserBot unavailable")
		}
		web := New(Deps{ControlPlane: true, Config: cfg, DB: manager, HostedUserBots: pool, Logger: webTestLogger()})
		t.Cleanup(web.ClosePrivateKnowledge)
		srv := httptest.NewTLSServer(web)
		t.Cleanup(srv.Close)
		return srv
	}
	a, b := control(), control()
	worker, err := userbotpool.Open(newTestConfigWithEnv(t, env), pdb, database.DialectMySQL)
	must(err)
	if worker == nil {
		t.Fatal("hosted UserBot worker unavailable")
	}

	request := func(s *httptest.Server, who *identity.SessionTokens, method, path string, body []byte, want int) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, s.URL+path, bytes.NewReader(body))
		must(err)
		req.Header.Set("Origin", s.URL)
		req.Header.Set("Content-Type", "application/json")
		if who != nil {
			if who.AccessToken != "" {
				req.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: who.AccessToken})
				req.Header.Set("X-CSRF-Token", who.CSRFToken)
			}
			if who.RefreshToken != "" {
				req.AddCookie(&http.Cookie{Name: cookieRefreshHTTPS, Value: who.RefreshToken})
			}
		}
		client := *s.Client()
		client.Timeout = 4 * time.Second
		res, err := client.Do(req)
		must(err)
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		must(err)
		if res.StatusCode != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, res.StatusCode, want, data)
		}
		return res, data
	}
	const userbots = "/api/v1/telegram/userbots"
	const logout, logoutAll, refresh = "/api/v1/auth/logout", "/api/v1/auth/logout-all", "/api/v1/auth/refresh"
	{
		const invite = "USERBOT-ATOMIC-SIGNUP"
		_, err := ident.CreateInviteCode(ctx, "", invite, 1, time.Hour)
		must(err)
		active := func() int {
			t.Helper()
			var n int
			must(raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_sessions WHERE user_id=? AND revoked_at IS NULL`,
				first.Principal.UserID).Scan(&n))
			return n
		}
		before := active()
		_, err = raw.ExecContext(ctx, `CREATE TRIGGER fixture_reject_session_audit BEFORE INSERT ON audit_events
			FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture audit unavailable'`)
		must(err)
		attempts := []struct {
			path string
			who  *identity.SessionTokens
			body []byte
			code string
		}{
			{"/api/v1/auth/login", nil, []byte(`{"username":"userbot_http","password":"SyntheticUserBot!2026"}`), "AUTH_STORE_UNAVAILABLE"},
			{"/api/v1/auth/register", nil, []byte(`{"invite_code":"USERBOT-ATOMIC-SIGNUP","username":"audit_rollback","display_name":"Fixture","password":"SyntheticUserBot!2026","tenant_name":"Fixture","locale":"en-US"}`), "AUTH_STORE_UNAVAILABLE"},
			{refresh, &identity.SessionTokens{RefreshToken: second.RefreshToken}, nil, "AUTH_STORE_UNAVAILABLE"},
			{logout, &identity.SessionTokens{RefreshToken: second.RefreshToken}, nil, "SESSION_REVOKE_FAILED"},
			{logoutAll, first, nil, "SESSION_REVOKE_FAILED"},
		}
		for _, attempt := range attempts {
			res, payload := request(a, attempt.who, http.MethodPost, attempt.path, attempt.body, http.StatusServiceUnavailable)
			if len(res.Cookies()) != 0 || !bytes.Contains(payload, []byte(attempt.code)) || active() != before {
				t.Fatalf("uncommitted session operation %s changed authentication state: %s", attempt.path, payload)
			}
		}
		var used, created int
		must(raw.QueryRowContext(ctx, `SELECT used_count FROM invite_codes WHERE code=?`, invite).Scan(&used))
		must(raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM platform_users WHERE username='audit_rollback'`).Scan(&created))
		if used != 0 || created != 0 {
			t.Fatal("registration changed the account or invitation without its audit")
		}
		request(b, second, http.MethodGet, userbots, nil, http.StatusOK)
		_, err = raw.ExecContext(ctx, "DROP TRIGGER fixture_reject_session_audit")
		must(err)
	}
	_, enrolled := request(a, first, http.MethodPost, userbots, []byte(`{"consent":true}`), http.StatusOK)
	var result struct{ Data struct{ ID string } }
	must(json.Unmarshal(enrolled, &result))
	id := result.Data.ID
	if id == "" {
		t.Fatal("authorization returned no ID")
	}
	path := userbots + "/" + id
	shown, enterSRP := make(chan struct{}), make(chan struct{})
	worked := make(chan error, 1)
	workCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	const qr, rawSession = "fixture-qr", "fixture-private-session"
	proofA, proofM1 := bytes.Repeat([]byte{1}, 256), bytes.Repeat([]byte{2}, 32)
	go func() {
		ok, err := worker.Step(workCtx, hostedHTTPLoginTransport{login: func(c context.Context, expected int64, d userbotpool.Dialog) error {
			if expected != telegramID {
				return errors.New("worker received the wrong Telegram identity")
			}
			if err := d.ShowQR(c, []byte(qr), time.Now().Add(time.Minute)); err != nil {
				return err
			}
			close(shown)
			select {
			case <-enterSRP:
			case <-c.Done():
				return c.Err()
			}
			proof, err := d.SRP(c, userbotpool.SRPParameters{G: 3, Salt1: []byte{1}, Salt2: []byte{2}, P: proofA, B: []byte{3}})
			if err != nil {
				return err
			}
			if !bytes.Equal(proof.A, proofA) || !bytes.Equal(proof.M1, proofM1) {
				return errors.New("worker received the wrong SRP proof")
			}
			return d.Accept(c, []byte(rawSession))
		}})
		if err == nil && !ok {
			err = errors.New("worker did not claim the login")
		}
		worked <- err
		close(worked)
	}()
	t.Cleanup(func() { cancel(); <-worked })
	select {
	case <-shown:
	case err := <-worked:
		t.Fatalf("worker stopped before publishing QR: %v", err)
	case <-workCtx.Done():
		t.Fatal("worker did not publish QR")
	}
	getPrompt := func(s *httptest.Server, who *identity.SessionTokens) userbotpool.Prompt {
		t.Helper()
		res, raw := request(s, who, http.MethodGet, path+"/prompt", nil, http.StatusOK)
		var p struct{ Data userbotpool.Prompt }
		must(json.Unmarshal(raw, &p))
		if res.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("authorization prompt is cacheable")
		}
		return p.Data
	}
	assertQR := func(who *identity.SessionTokens) {
		t.Helper()
		if p := getPrompt(b, who); p.Kind != "qr" || string(p.QR) != qr || p.Until <= time.Now().UnixMilli() {
			t.Fatal("second control plane could not read the worker QR")
		}
	}
	assertQR(first)

	_, err = raw.ExecContext(ctx, `CREATE TRIGGER userbot_logout_fixture BEFORE UPDATE ON auth_sessions
		FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture revocation unavailable'`)
	must(err)
	for _, endpoint := range []string{logout, logoutAll} {
		res, payload := request(a, first, http.MethodPost, endpoint, nil, http.StatusServiceUnavailable)
		if len(res.Cookies()) != 0 || !bytes.Contains(payload, []byte(`"SESSION_REVOKE_FAILED"`)) {
			t.Fatalf("failed revocation cleared the client session or used the wrong error: %s", payload)
		}
		assertQR(first)
		assertQR(second)
	}
	_, err = raw.ExecContext(ctx, `DROP TRIGGER userbot_logout_fixture`)
	must(err)

	close(enterSRP)
	var prompt userbotpool.Prompt
	for workCtx.Err() == nil {
		prompt = getPrompt(a, first)
		if prompt.Kind == "srp" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if prompt.Nonce == "" || prompt.SRP == nil || prompt.Kind != "srp" {
		t.Fatal("first control plane did not read the worker SRP challenge")
	}
	proof, err := json.Marshal(userbotpool.Proof{Nonce: prompt.Nonce, A: proofA, M1: proofM1})
	must(err)
	lock, err := raw.BeginTx(workCtx, nil)
	must(err)
	defer lock.Rollback()
	var held string
	must(lock.QueryRowContext(workCtx, `SELECT id FROM tenant_userbots WHERE tenant_id=? AND id=? FOR UPDATE`,
		first.Principal.TenantID, id).Scan(&held))
	inFlight, err := http.NewRequestWithContext(workCtx, http.MethodPost, b.URL+path+"/proof", bytes.NewReader(proof))
	must(err)
	inFlight.Header.Set("Origin", b.URL)
	inFlight.Header.Set("Content-Type", "application/json")
	inFlight.Header.Set("X-CSRF-Token", first.CSRFToken)
	inFlight.AddCookie(&http.Cookie{Name: cookieNameHTTPS, Value: first.AccessToken})
	type proofOutcome struct {
		status int
		err    error
	}
	proofFinished := make(chan proofOutcome, 1)
	go func() {
		res, err := b.Client().Do(inFlight)
		if err != nil {
			proofFinished <- proofOutcome{err: err}
			return
		}
		res.Body.Close()
		proofFinished <- proofOutcome{status: res.StatusCode}
	}()
	lockWait, stopWait := context.WithTimeout(workCtx, 3*time.Second)
	defer stopWait()
	for {
		var waiting int
		must(raw.QueryRowContext(lockWait, `SELECT COUNT(*) FROM information_schema.PROCESSLIST
			WHERE DB=DATABASE() AND INFO LIKE 'SELECT a.generation,a.fence FROM tenant_userbots a WHERE%'`).Scan(&waiting))
		if waiting > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	stopWait()
	request(a, first, http.MethodPost, logout, nil, http.StatusOK)
	must(lock.Rollback())
	select {
	case result := <-proofFinished:
		must(result.err)
		if result.status != http.StatusForbidden {
			t.Fatalf("in-flight proof survived committed logout: HTTP %d", result.status)
		}
	case <-workCtx.Done():
		t.Fatal("proof did not finish after the account lock was released")
	}
	var saved int
	must(raw.QueryRowContext(workCtx, `SELECT COUNT(*) FROM tenant_userbots WHERE tenant_id=? AND id=? AND proof_box IS NOT NULL`,
		first.Principal.TenantID, id).Scan(&saved))
	if saved != 0 {
		t.Fatal("a revoked browser saved a proof while the account row was locked")
	}
	request(b, first, http.MethodGet, path+"/prompt", nil, http.StatusUnauthorized)
	request(b, first, http.MethodPost, path+"/proof", proof, http.StatusUnauthorized)
	if p := getPrompt(b, second); p.Kind != "srp" || p.Nonce != prompt.Nonce {
		t.Fatal("another valid owner session could not resume the same challenge")
	}
	request(b, second, http.MethodPost, path+"/proof", proof, http.StatusOK)
	select {
	case err := <-worked:
		must(err)
	case <-workCtx.Done():
		t.Fatal("worker did not finish after the second control plane accepted proof")
	}
	_, rawList := request(a, second, http.MethodGet, userbots, nil, http.StatusOK)
	var list struct {
		Data struct{ Items []userbotpool.Account }
	}
	must(json.Unmarshal(rawList, &list))
	if items := list.Data.Items; len(items) != 1 || items[0].ID != id || items[0].State != "ready" {
		t.Fatalf("first control plane did not observe the ready account: %+v", items)
	}

	third := issue()
	refreshOnly := &identity.SessionTokens{RefreshToken: third.RefreshToken}
	request(a, refreshOnly, http.MethodPost, logout, nil, http.StatusOK)
	request(b, refreshOnly, http.MethodPost, refresh, nil, http.StatusUnauthorized)
	// A different browser session remains valid after a single-device logout.
	request(b, &identity.SessionTokens{RefreshToken: second.RefreshToken}, http.MethodPost, refresh, nil, http.StatusOK)
	all, sibling := issue(), issue()
	request(a, all, http.MethodPost, logoutAll, nil, http.StatusOK)
	request(b, all, http.MethodGet, userbots, nil, http.StatusUnauthorized)
	request(b, sibling, http.MethodGet, userbots, nil, http.StatusUnauthorized)
	request(a, nil, http.MethodPost, logout, nil, http.StatusOK)
}
