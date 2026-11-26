// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOriginalRoleGroup(t *testing.T) {
	makeCfg := func(values string) *config.Config {
		t.Helper()
		dir := t.TempDir()
		p := filepath.Join(dir, ".env")
		if e := os.WriteFile(p, []byte(values), 0600); e != nil {
			t.Fatal(e)
		}
		return config.New(p, filepath.Join(dir, "config.json"))
	}
	const main = "SAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nSAKURA_MAIN_TRANSPORT=webhook\nSAKURA_WORKER_MODE=external\n"
	roles, e := originalRoles(makeCfg(main + "QA_BOT_ENABLED=false\n"))
	if e != nil || len(roles) != 2 || roles[0].name != "sakura-main" || roles[1].args[1] != "platform" {
		t.Fatalf("original group: %+v %v", roles, e)
	}
	const shared = "QA_BOT_ENABLED=true\nQA_BOT_EXEC_MODE=external\nQA_BOT_TOKEN=4444:fixture\nQA_BOT_TRANSPORT=webhook\nINTERNAL_SERVICE_SECRET=separate_test_bridge_fixture\nASSISTANT_WEBHOOK_SECRET=original_qa_fixture_ABCD1234567890\nASSISTANT_WEBHOOK_PUBLIC_URL=https://console.example.org/webhooks/telegram/bot/assistant\n"
	roles, e = originalRoles(makeCfg(main + shared))
	if e != nil || len(roles) != 3 || roles[2].name != "sakura-qa" {
		t.Fatalf("shared QA: %+v %v", roles, e)
	}
	nativeMain := strings.Replace(main, "SAKURA_MAIN_TRANSPORT=webhook", "SAKURA_MAIN_TRANSPORT=mtproto", 1)
	roles, e = originalRoles(makeCfg(nativeMain + shared))
	if e != nil || len(roles) != 3 {
		t.Fatalf("QA transport must be independently switchable: %+v %v", roles, e)
	}
	for _, extra := range []string{"QA_BOT_ENABLED=true\nQA_BOT_EXEC_MODE=subprocess\n", "QA_BOT_ENABLED=true\nQA_BOT_EXEC_MODE=external\nQA_BOT_TRANSPORT=polling\n"} {
		if _, e := originalRoles(makeCfg(main + extra)); e == nil {
			t.Fatal("duplicate or unconfigured receiver accepted")
		}
	}
}
