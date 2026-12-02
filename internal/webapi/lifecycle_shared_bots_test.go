// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"slices"
	"testing"
)

func TestTenantLifecycleSharedBotIDsIncludeHostedAssistant(t *testing.T) {
	cfg := newTestConfigWithEnv(t, `TELEGRAM_BOT_TOKEN=101:fixture
QA_BOT_TOKEN=202:fixture
HOSTED_ASSISTANT_BOT_TOKEN=" 303:fixture "
`)
	if got := tenantLifecycleSharedBotIDs(cfg); !slices.Equal(got, []int64{101, 202, 303}) {
		t.Fatalf("unexpected shared routing accounts: %v", got)
	}
}
