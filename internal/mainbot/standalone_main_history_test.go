// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mainbot

import (
	"path/filepath"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
)

func TestStandaloneMainHistoryRPCIsOptInAndInMemory(t *testing.T) {
	dir := t.TempDir()
	load := func() *config.Config {
		return config.New(filepath.Join(dir, ".env"), filepath.Join(dir, "config.json"))
	}
	t.Setenv(standaloneMainHistoryRPC, "")
	t.Setenv("TELEGRAM_API_ID", "12345")
	t.Setenv("TELEGRAM_API_HASH", "fixture-hash")
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:fixture")
	if _, enabled, err := standaloneMainHistoryOptions(load()); enabled || err != nil {
		t.Fatalf("default history RPC enabled=%v err=%v", enabled, err)
	}
	t.Setenv(standaloneMainHistoryRPC, "true")
	opts, enabled, err := standaloneMainHistoryOptions(load())
	if err != nil || !enabled || !opts.RPCOnly || opts.SessionPath != "" || opts.APIID != 12345 {
		t.Fatalf("unexpected opt-in history RPC options: enabled=%v rpc-only=%v session=%q err=%v", enabled, opts.RPCOnly, opts.SessionPath, err)
	}
	t.Setenv("TELEGRAM_API_HASH", "")
	if _, enabled, err = standaloneMainHistoryOptions(load()); !enabled || err == nil {
		t.Fatalf("expected incomplete credentials error, enabled=%v err=%v", enabled, err)
	}
}
