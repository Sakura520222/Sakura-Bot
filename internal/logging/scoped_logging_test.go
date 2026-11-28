// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package logging

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func TestScopedHandlerProtectsBothSinks(t *testing.T) {
	opts := DefaultMainOptions()
	opts.BaseLogFilePath = filepath.Join(t.TempDir(), "service.log")
	opts.LogToConsole = false
	logger, handler, path, err := SetupMain(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	var console bytes.Buffer
	handler.st.console = &console

	trace := QueueTraceID("queue-test", "42", "7")
	ctx := WithOperation(t.Context(), trace, "assistant")
	ctx = WithSubject(ctx, "worker-tenant", "worker-community", "worker-actor")
	if _, ok := tenant.FromContext(ctx); ok {
		t.Fatal("log subjects must not grant tenant context")
	}
	ctx = tenant.WithContext(ctx, tenant.Context{
		TenantID: "verified-tenant", CommunityID: "verified-community", ActorID: "verified-actor",
	})
	expectedSecrets := []string{"api-secret-canary", "bearer-canary", "cookie-canary", "session-canary",
		"url-password-canary", "telegram-token-canary", "query-canary", "error-dsn-canary", "opaque-map-canary"}
	logger.With("tenant_id", "forged-tenant", "apiKey", expectedSecrets[0]).
		WithGroup("request").
		InfoContext(ctx, "request received\ncontinued", "status", 200,
			slog.Group("headers", slog.String("Authorization", "Bearer "+expectedSecrets[1]),
				slog.String("Set-Cookie", "session="+expectedSecrets[2])),
			"sessionBox", []byte(expectedSecrets[3]),
			"url", "https://reader:"+expectedSecrets[4]+"@example.test/bot123:"+expectedSecrets[5]+"/getMe?token="+expectedSecrets[6],
			"error", errors.New("connection refused for mysql:"+expectedSecrets[7]+"@tcp(example.test:3306)/db"),
			"payload", map[string]string{"key": expectedSecrets[8]})
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []string{console.String(), string(file)} {
		for _, secret := range expectedSecrets {
			if strings.Contains(got, secret) {
				t.Fatalf("credential leaked into sink: %q", got)
			}
		}
		for _, want := range []string{"tenant_id=verified-tenant", "community_id=verified-community", "actor_id=verified-actor",
			"trace_id=" + trace, "account_id=assistant", "request.status=200", "request.headers.Authorization=[REDACTED]",
			"example.test", `request received\ncontinued`} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in %q", want, got)
			}
		}
		if strings.Count(got, "\n") != 1 || strings.Count(got, "tenant_id=") != 1 || strings.Contains(got, "forged-tenant") {
			t.Fatalf("unexpected scope or record boundary: %q", got)
		}
	}
}

func TestRedactFormattedCredentials(t *testing.T) {
	for _, example := range []string{
		`responded with access_token="credential-canary"`,
		`headers={"Cookie":["session=credential-canary","another=second-canary"]}`,
		`Cookie: session=credential-canary; another=second-canary`,
		`Cookie=session=credential-canary; another=second-canary`,
		`Authorization: Basic credential-canary`,
		`X-Telegram-Bot-Api-Secret-Token: credential-canary`,
		`request failed (Bearer credential-canary)`,
		`https://api.telegram.org/file/bot237546%3Acredential-canary/image.png`,
		`getMe failed: sessionString='credential-canary'`,
	} {
		got := RedactText(example)
		if strings.Contains(got, "-canary") || !strings.Contains(got, masked) {
			t.Errorf("formatted credential was not masked: %q", got)
		}
		if RedactText(got) != got {
			t.Errorf("masking twice changed %q", got)
		}
	}
}
