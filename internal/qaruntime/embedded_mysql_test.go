// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package qaruntime

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/httpbridge"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-sql-driver/mysql"
	"github.com/go-telegram/bot"
)

func TestMySQLEmbeddedAssistantPolling(t *testing.T) {
	pool := isolatedQABillingDB(t)
	dsn, err := mysql.ParseDSN(os.Getenv("MYSQL_TEST_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	var name string
	if err := pool.QueryRowContext(t.Context(), "SELECT DATABASE()").Scan(&name); err != nil {
		t.Fatal(err)
	}
	migrations, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	migrations.LockName = name
	if _, err := migrations.Apply(t.Context(), pool); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	credentials := fmt.Sprintf("MYSQL_USER=%s\nMYSQL_PASSWORD=%s\nMYSQL_DATABASE=%s\n", dsn.User, dsn.Passwd, name)
	if dsn.Net == "unix" {
		credentials += "MYSQL_UNIX_SOCKET=" + dsn.Addr + "\n"
	} else {
		host, port, err := net.SplitHostPort(dsn.Addr)
		if err != nil {
			t.Fatal(err)
		}
		credentials += "MYSQL_HOST=" + host + "\nMYSQL_PORT=" + port + "\n"
	}
	const token = "81:embedded-fixture"
	settings := credentials + "SAKURA_DEPLOY_MODE=self_hosted\nTELEGRAM_BOT_TOKEN=82:fixture\nQA_BOT_TOKEN=" + token +
		"\nQA_BOT_ENABLED=true\nQA_BOT_TRANSPORT=polling\nWEBUI_ENABLED=true\nLOG_TO_FILE=false\nGOMEMLIMIT=96MiB\n" +
		config.KeyVectorDBPath + "=" + filepath.Join(dir, "vectors") + "\n"
	env := filepath.Join(dir, "service.env")
	file := filepath.Join(dir, "config.json")
	for path, content := range map[string]string{env: settings, file: "{}"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.New(env, file)
	if err := cfg.InitForService(); err != nil {
		t.Fatal(err)
	}

	polling := make(chan struct{})
	var firstPoll sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot" + token + "/getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":81,"is_bot":true,"first_name":"Fixture","username":"qasakura_fixture_bot"}}`)
		case "/bot" + token + "/getWebhookInfo":
			fmt.Fprint(w, `{"ok":true,"result":{"url":"","pending_update_count":0}}`)
		case "/bot" + token + "/setMyCommands":
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "/bot" + token + "/getUpdates":
			firstPoll.Do(func() { close(polling) })
			select {
			case <-r.Context().Done():
			case <-time.After(100 * time.Millisecond):
				fmt.Fprint(w, `{"ok":true,"result":[]}`)
			}
		default:
			t.Errorf("unexpected Telegram method: %s", filepath.Base(r.URL.Path))
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	links := &WikiLinks{}
	logger := slog.Default()
	memoryBefore := debug.SetMemoryLimit(-1)
	exited := make(chan struct{})
	var code int
	go func() {
		defer close(exited)
		code = runAssistant(ctx, cancel, cfg, tg.NewDirectBotAPI(tg.WithDirectBaseURL(upstream.URL)),
			[]bot.Option{bot.WithServerURL(upstream.URL)}, &embeddedAssistant{logger: logger, wiki: links})
	}()
	defer func() { cancel(); <-exited }()
	select {
	case <-polling:
	case <-exited:
		t.Fatalf("assistant stopped before polling with exit code %d", code)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	if slog.Default() != logger || debug.SetMemoryLimit(-1) != memoryBefore {
		t.Fatal("embedded assistant replaced process-wide logging or memory settings")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://internal/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := (httpbridge.Transport{Handler: links.Assistant}).RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "内部助手认证失败") {
		t.Fatalf("local Wiki authentication: status=%d body=%q error=%v", response.StatusCode, body, err)
	}
	cancel()
	<-exited
	if code != 0 || links.Assistant() != nil {
		t.Fatalf("assistant shutdown: exit code %d, attached handler=%t", code, links.Assistant() != nil)
	}
}
