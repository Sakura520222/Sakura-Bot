// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/qaruntime"
	qatg "github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-sql-driver/mysql"
	"github.com/go-telegram/bot"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgtest/cluster"
)

func TestMySQLAllInOneLocalConsole(t *testing.T) {
	credentials := allInOneDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	previousLogger, previousLanguage, previousAppeal := slog.Default(), i18n.GetLanguage(), qatg.MenuAppeal
	defer func() {
		slog.SetDefault(previousLogger)
		i18n.SetLanguage(previousLanguage)
		qatg.MenuAppeal = previousAppeal
	}()

	const mainToken = "901:main-fixture"
	const qaToken = "902:qa-fixture"
	const setupToken = "all-in-one-private-fixture-setup-token"
	const password = "Local-Console-Fixture-Password-2026!"
	updatesDate := int(time.Now().Unix())
	telegramServer := cluster.NewCluster(cluster.Options{})
	telegramServer.Dispatch(2, "fixture")
	telegramServer.Common().
		Vector(tg.UsersGetUsersRequestTypeID, &tg.User{ID: 901, Self: true, Bot: true, FirstName: "Main", Username: "fixture_main_bot"}).
		Result(tg.UpdatesGetStateRequestTypeID, &tg.UpdatesState{Date: updatesDate, Pts: 1, Seq: 1}).
		Result(tg.UpdatesGetDifferenceRequestTypeID, &tg.UpdatesDifferenceEmpty{Date: updatesDate, Seq: 1}).
		Result(tg.BotsSetBotCommandsRequestTypeID, &tg.BoolTrue{})
	telegramDone := make(chan error, 1)
	go func() { telegramDone <- telegramServer.Up(ctx) }()
	defer func() { cancel(); <-telegramDone }()
	select {
	case <-telegramServer.Ready():
	case <-ctx.Done():
		t.Fatal("MTProto fixture did not start", ctx.Err())
	}

	polling := make(chan struct{})
	var firstPoll sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot" + qaToken + "/getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":902,"is_bot":true,"first_name":"Fixture","username":"fixture_qa_bot"}}`)
		case "/bot" + qaToken + "/getWebhookInfo":
			fmt.Fprint(w, `{"ok":true,"result":{"url":"","pending_update_count":0}}`)
		case "/bot" + qaToken + "/setMyCommands":
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/bot" + qaToken + "/getUpdates":
			firstPoll.Do(func() { close(polling) })
			select {
			case <-r.Context().Done():
			case <-time.After(100 * time.Millisecond):
				fmt.Fprint(w, `{"ok":true,"result":[]}`)
			}
		default:
			t.Errorf("unexpected Bot API method: %s", filepath.Base(r.URL.Path))
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	reserved, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer reserved.Close()
	port := fmt.Sprint(reserved.Addr().(*net.TCPAddr).Port)
	origin := "http://127.0.0.1:" + port
	t.Setenv("WEBUI_HOST", "127.0.0.1")
	t.Setenv("WEBUI_PORT", port)

	dir := t.TempDir()
	staticDir := os.Getenv("SAKURA_TEST_WEB_DIST")
	if staticDir == "" {
		staticDir = t.TempDir()
		if err := os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<!doctype html><title>Sakura console</title>"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entry, err := os.ReadFile(filepath.Join(staticDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(staticDirEnv, staticDir)
	envPath := filepath.Join(dir, ".env")
	settings := credentials + "SAKURA_DEPLOY_MODE=self_hosted\nTELEGRAM_BOT_TOKEN=" + mainToken +
		"\nTELEGRAM_API_ID=1\nTELEGRAM_API_HASH=fixture-hash\nUSERBOT_ENABLED=false\nSAKURA_NOTIFY_STARTUP=false\nQA_BOT_TOKEN=" + qaToken +
		"\nQA_BOT_ENABLED=true\nQA_BOT_TRANSPORT=polling\nWEBUI_ENABLED=true\nLOG_TO_FILE=false\nWEBUI_SETUP_TOKEN=" + setupToken +
		"\nVECTOR_DB_PATH=" + filepath.Join(dir, "vectors") + "\n"
	if err := os.WriteFile(envPath, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(envPath, filepath.Join(dir, "config.json"))
	if err := reserved.Close(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var appErr error
	go func() {
		defer close(done)
		appErr = run(ctx, cfg, Options{
			AllInOne: true,
			configureMain: func(opts *telegram.Options) {
				opts.DC = 2
				opts.DCList = telegramServer.List()
				opts.Resolver = telegramServer.Resolver()
				opts.PublicKeys = telegramServer.Keys()
			},
			assistantAPI: qaruntime.TelegramAPI{
				Direct:  qatg.NewDirectBotAPI(qatg.WithDirectBaseURL(upstream.URL)),
				Options: []bot.Option{bot.WithServerURL(upstream.URL)},
			},
		})
	}()
	defer func() {
		cancel()
		select {
		case <-done:
			if appErr != nil && !errors.Is(appErr, context.Canceled) {
				t.Error("All-in-One shutdown", appErr)
			}
		case <-time.After(15 * time.Second):
			t.Error("All-in-One did not shut down")
		}
	}()
	select {
	case <-polling:
	case <-done:
		t.Fatal("All-in-One stopped before assistant received updates", appErr)
	case <-ctx.Done():
		t.Fatal("assistant did not start after the main MTProto connection", ctx.Err())
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 8 * time.Second}
	request := func(method, path, body, csrf string, want int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", origin)
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer response.Body.Close()
		content, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
		if err != nil || response.StatusCode != want {
			t.Fatalf("%s %s: %d with %s, reading: %v", method, path, response.StatusCode, content, err)
		}
		return content
	}
	request(http.MethodGet, "/api/health/ready", "", "", http.StatusOK)
	if got := request(http.MethodGet, "/login", "", "", http.StatusOK); string(got) != string(entry) {
		t.Fatal("the application did not serve the WebUI index")
	}
	setup := fmt.Sprintf(`{"username":"console-owner","password":%q,"setup_token":%q}`, password, setupToken)
	request(http.MethodPost, "/api/v1/auth/setup", setup, "", http.StatusCreated)
	client.Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	login := fmt.Sprintf(`{"username":"console-owner","password":%q}`, password)
	request(http.MethodPost, "/api/v1/auth/login", login, "", http.StatusOK)
	var session struct {
		Data struct {
			Authenticated bool   `json:"authenticated"`
			Owner         bool   `json:"is_platform_owner"`
			CSRF          string `json:"csrf_token"`
		}
	}
	if err := json.Unmarshal(request(http.MethodGet, "/api/v1/auth/session", "", "", http.StatusOK), &session); err != nil ||
		!session.Data.Authenticated || !session.Data.Owner || session.Data.CSRF == "" {
		t.Fatal("plain-HTTP password login did not create an administrator session", err)
	}
	request(http.MethodGet, "/api/v1/admin/overview", "", "", http.StatusOK)
	var status struct {
		Data struct {
			Assistant struct {
				Running bool `json:"running"`
				PID     *int `json:"pid"`
			} `json:"qa_bot"`
		}
	}
	readStatus := func() {
		t.Helper()
		if err := json.Unmarshal(request(http.MethodGet, "/api/system/status", "", "", http.StatusOK), &status); err != nil {
			t.Fatal(err)
		}
	}
	readStatus()
	if !status.Data.Assistant.Running || status.Data.Assistant.PID == nil || *status.Data.Assistant.PID != os.Getpid() {
		t.Fatalf("assistant did not run inside the main process: %+v", status.Data.Assistant)
	}
	var result struct{ Success bool }
	if err := json.Unmarshal(request(http.MethodPost, "/api/system/qa-bot/stop", "{}", session.Data.CSRF, http.StatusOK), &result); err != nil || !result.Success {
		t.Fatal("the administrator could not stop the embedded assistant", err)
	}
	readStatus()
	if status.Data.Assistant.Running || status.Data.Assistant.PID != nil {
		t.Fatal("assistant was still active after stopping")
	}
	request(http.MethodGet, "/api/health/ready", "", "", http.StatusOK)
}

func allInOneDatabase(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("MYSQL_TEST_DSN")
	if raw == "" {
		t.Skip("MYSQL_TEST_DSN required")
	}
	dsn, err := mysql.ParseDSN(raw)
	if err != nil {
		t.Fatal(err)
	}
	dsn.DBName = ""
	admin, err := sql.Open("mysql", dsn.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := "sakura_allinone_" + database.NewUUIDv7Hex()
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name+" CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+name); err != nil {
			t.Error(err)
		}
	})
	env := fmt.Sprintf("MYSQL_USER=%s\nMYSQL_PASSWORD=%s\nMYSQL_DATABASE=%s\n", dsn.User, dsn.Passwd, name)
	if dsn.Net == "unix" {
		return env + "MYSQL_UNIX_SOCKET=" + dsn.Addr + "\n"
	}
	host, port, err := net.SplitHostPort(dsn.Addr)
	if err != nil {
		t.Fatal(err)
	}
	return env + "MYSQL_HOST=" + host + "\nMYSQL_PORT=" + port + "\n"
}
