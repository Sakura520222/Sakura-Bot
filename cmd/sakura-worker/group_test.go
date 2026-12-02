// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/process"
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

func TestOriginalGroupReloadDrainsExternalQA(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SAKURA_GROUP_TEST_DIR", dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	roles := []childRole{
		{name: "sakura-main", args: []string{"-test.run=^TestGroupFixtureChild$"}},
		{name: "sakura-qa", args: []string{"-test.run=^TestGroupFixtureChild$"}},
	}
	for _, role := range roles {
		path := filepath.Join(dir, role.name)
		if runtime.GOOS == "windows" {
			path += ".exe"
		}
		if err := os.WriteFile(path, data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now()
	if err := runOriginalRoles(t.Context(), filepath.Join(dir, "supervisor"), roles); !errors.Is(err, process.ErrServiceGroupReload) {
		t.Fatalf("unexpected process group result: %v", err)
	}
	if time.Since(started) >= 25*time.Second {
		t.Fatal("the group did not stop waiting for the old assistant")
	}
}

func TestGroupFixtureChild(t *testing.T) {
	dir := os.Getenv("SAKURA_GROUP_TEST_DIR")
	if dir == "" || os.Getenv(process.ServiceGroupChildEnv) != "true" {
		return
	}
	ready := filepath.Join(dir, "assistant-started")
	if strings.HasPrefix(filepath.Base(os.Args[0]), "sakura-qa") {
		if err := os.WriteFile(ready, nil, 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Second)
		return
	}
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		if _, err := os.Stat(ready); err == nil {
			os.Exit(process.ServiceGroupReloadExitCode)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("assistant did not start")
}
