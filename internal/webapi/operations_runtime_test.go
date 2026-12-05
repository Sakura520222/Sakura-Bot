// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/handlers"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	botapi "github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/Sakura520222/Sakura-Bot/internal/vectors"
	sdkbot "github.com/go-telegram/bot"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tgerr"
)

func TestMySQLRuntimeObservationsV61(t *testing.T) {
	raw := isolatedMySQLWikiStore(t).DB
	ctx := t.Context()
	lock := "runtime-" + database.NewUUIDv7Hex()
	migrate := func(version int) {
		t.Helper()
		r, err := database.NewMigrationRunner(tenantstore.P0Migrations()[:version]...)
		if err != nil {
			t.Fatal(err)
		}
		r.LockName = lock
		if _, err := r.Apply(ctx, raw); err != nil {
			t.Fatal(err)
		}
	}
	migrate(60)
	mgr := &db.Manager{DB: raw}
	cfg := newTestConfigWithEnv(t, "SAKURA_METRICS_TOKEN=runtime-test-secret\n")
	scrape := func(server *Server) string {
		t.Helper()
		req := httptest.NewRequest("GET", "/metrics", nil)
		req.Header.Set("Authorization", "Bearer runtime-test-secret")
		out := httptest.NewRecorder()
		server.ServeHTTP(out, req)
		if out.Code != 200 {
			t.Fatalf("metrics status %d", out.Code)
		}
		return out.Body.String()
	}
	requireMetrics(t, scrape(New(Deps{Config: cfg, DB: mgr})), []string{
		"sakura_operations_snapshot_up 1", "sakura_runtime_observations_up 0",
	})
	migrate(61)
	migrate(61)

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`)
		case strings.HasSuffix(r.URL.Path, "/editMessageText"):
			fmt.Fprint(w, `{"ok":false,"error_code":429}`)
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":120}}`)
		case strings.HasSuffix(r.URL.Path, "/points/query"):
			fmt.Fprint(w, `{"status":"ok","result":{"points":[]}}`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/collections/sakura_private_"):
			fmt.Fprint(w, `{"status":"ok","result":{"config":{"params":{"vectors":{"size":2,"distance":"Cosine"}}},"payload_schema":{"tenant_id":{"data_type":"keyword"},"community_id":{"data_type":"keyword"},"managed_chat_id":{"data_type":"keyword"},"visibility":{"data_type":"keyword"}}}}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"ok":false,"error_code":400}`)
		}
	}))
	defer mock.Close()

	q, err := vectorstore.NewQdrant(mock.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	scopeCtx := tenant.WithContext(ctx, tenant.Context{TenantID: tenant.DefaultTenantID})
	scope, err := vectorstore.NewScope(scopeCtx, &tenant.ManagedChat{
		TenantID: tenant.DefaultTenantID, ID: "fixture-private-channel", CommunityID: tenant.DefaultCommunityID,
	}, vectorstore.Model{ID: "fixture-private-model", Dimension: 2})
	if err != nil {
		t.Fatal(err)
	}

	// Each publisher represents a separate process using the same installation.
	publish := func(method string) {
		t.Helper()
		stop := opmetrics.Start(ctx, mgr.PlatformDB(), nil)
		defer stop()
		client := botapi.NewDirectBotAPI(botapi.WithDirectBaseURL(mock.URL)).ForAccount(opmetrics.Custom)
		var flood *botapi.RetryAfterError
		if err := client.CallMethodOnce(ctx, "123:fixture-private-bot", method, nil, nil); !errors.As(err, &flood) {
			t.Fatalf("expected upstream flood response, got %v", err)
		}
		if err := client.CallMethodOnce(ctx, "123:fixture-private-bot", "badRequest", nil, nil); err == nil {
			t.Fatal("fixture bad request succeeded")
		}
		if _, err := q.Search(scopeCtx, scope, []float32{1, 0}, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Search(scopeCtx, scope, []float32{1}, 1); !errors.Is(err, vectorstore.ErrInvalidInput) {
			t.Fatalf("invalid vector: %v", err)
		}
	}
	publish("sendMessage")
	publish("editMessageText")
	func() {
		stop := opmetrics.Start(ctx, mgr.PlatformDB(), nil)
		defer stop()
		sdk, err := sdkbot.New("123:fixture-private-bot", sdkbot.WithServerURL(mock.URL), sdkbot.WithSkipGetMe())
		if err != nil {
			t.Fatal(err)
		}
		submission := handlers.TGClientAdapter{Client: botapi.NewClient(sdk, nil, botapi.DefaultAPITimeout)}
		var flood *sdkbot.TooManyRequestsError
		if _, err := submission.GetFile(ctx, "fixture-private-file"); !errors.As(err, &flood) {
			t.Fatalf("expected upstream SDK flood response, got %v", err)
		}
		limited := mtproto.ObserveFloodWaits(opmetrics.UserBot).Handle(telegram.InvokeFunc(
			func(context.Context, bin.Encoder, bin.Decoder) error {
				return tgerr.New(420, "FLOOD_WAIT_13")
			},
		))
		if err := limited.Invoke(ctx, nil, nil); err == nil {
			t.Fatal("fixture RPC flood did not propagate")
		}
		sqlite := vectors.NewReadWrite(t.TempDir(), 2)
		defer sqlite.Close()
		if _, err := sqlite.Search(ctx, []float32{1, 0}, vectors.Options{}); err != nil {
			t.Fatal(err)
		}
	}()

	server := New(Deps{Config: cfg, DB: mgr})
	webTestResponse(t, server, "GET", "/metrics", "", "", 401)
	body := scrape(server)
	requireMetrics(t, body, []string{
		"sakura_runtime_observations_up 1",
		`sakura_telegram_flood_wait_total{transport="bot_api",account="custom"} 2`,
		`sakura_telegram_flood_wait_total{transport="bot_api",account="assistant"} 1`,
		`sakura_telegram_flood_wait_total{transport="mtproto",account="userbot"} 1`,
		`sakura_telegram_flood_wait_total{transport="bot_api",account="other"} 0`,
		`sakura_vector_search_duration_seconds_count{backend="qdrant"} 2`,
		`sakura_vector_search_duration_seconds_bucket{backend="qdrant",le="+Inf"} 2`,
		`sakura_vector_search_duration_seconds_count{backend="sqlite"} 1`,
		"sakura_userbot_ready_accounts 0",
		"sakura_userbot_online_accounts 0",
		"sakura_userbot_online_ratio 0",
	})
	if strings.Contains(body, "fixture-private") || strings.Contains(body, "runtime-test-secret") {
		t.Fatal("runtime observations disclosed a private identifier or credential")
	}
}
