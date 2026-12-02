// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package runtimeconfig

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/sharedcache"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/poll"
	"github.com/Sakura520222/Sakura-Bot/internal/summary"
	"github.com/go-sql-driver/mysql"
)

func TestMySQLEncryptedRuntimeConfig(t *testing.T) {
	raw := os.Getenv("MYSQL_TEST_DSN")
	if raw == "" {
		t.Skip("MYSQL_TEST_DSN is not configured")
	}
	dbc, err := mysql.ParseDSN(raw)
	if err != nil {
		t.Fatal(err)
	}
	dbc.DBName = ""
	admin, err := sql.Open("mysql", dbc.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "sakura_config_test_" + database.NewUUIDv7Hex()
	if _, err := admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
			t.Error(err)
		}
	}()
	dbc.DBName = name
	db, err := sql.Open("mysql", dbc.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runner, err := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if err != nil {
		t.Fatal(err)
	}
	runner.LockName = name
	if _, err = runner.Apply(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	pdb := database.NewPlatformDB(db)
	makeConfig := func(seed string) *config.Config {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, []byte(seed), 0600); err != nil {
			t.Fatal(err)
		}
		env := filepath.Join(dir, ".env")
		settings := "SAKURA_DEPLOY_MODE=saas\nSAKURA_MASTER_KEK=" + strings.Repeat("ae", 32) + "\nREDIS_URL=" + os.Getenv("SAKURA_TEST_REDIS_URL") + "\n"
		if err := os.WriteFile(env, []byte(settings), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := config.New(env, path)
		if err := cfg.InitForService(); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	const seed = `{"counter":0,"integration_private_key":"synthetic-secret-value","language":"en-US"}`
	a, b := makeConfig(seed), makeConfig("invalid unused seed")
	cache, err := sharedcache.Open(a)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	detachA, err := Attach(t.Context(), a, pdb, database.DialectMySQL, cache)
	if err != nil {
		t.Fatal(err)
	}
	defer detachA()
	detachB, err := Attach(t.Context(), b, pdb, database.DialectMySQL, cache)
	if err != nil {
		t.Fatal(err)
	}
	defer detachB()
	t.Run("deployment environment", func(t *testing.T) {
		ctx := t.Context()
		dir := t.TempDir()
		envPath := filepath.Join(dir, ".env")
		const secret = "synthetic-deployment-secret"
		const bootstrap = "SAKURA_IN_PLACE=true\r\nMYSQL_HOST=fixture-db\r\n"
		legacy := bootstrap + "LLM_API_KEY=" + secret + "\r\nLLM_MODEL=legacy\r\n"
		if err := os.WriteFile(envPath, []byte(legacy), 0600); err != nil {
			t.Fatal(err)
		}
		keys, err := KeyRing(a, true)
		if err != nil {
			t.Fatal(err)
		}
		store := NewDeploymentEnvironment(pdb.Scoped(), keys, database.DialectMySQL)
		start := func() *config.Config {
			t.Helper()
			cfg := config.New(envPath, filepath.Join(dir, "config.json"))
			detach, err := cfg.AttachDeploymentEnvironment(ctx, store)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(detach)
			return cfg
		}
		cfg := start()
		var encrypted string
		if err := db.QueryRowContext(ctx, `SELECT payload FROM tenant_configs WHERE tenant_id=? AND namespace=?`, tenant.DefaultTenantID, deploymentEnvironmentNamespace).Scan(&encrypted); err != nil {
			t.Fatal(err)
		}
		if encrypted == "" || strings.Contains(encrypted, secret) {
			t.Fatal("deployment credential was not encrypted")
		}
		plan, err := cfg.MigrateDeploymentEnvironmentFile(ctx, "check")
		if err != nil || len(plan.Keys) != 2 {
			t.Fatalf("unexpected migration plan %v %v", plan, err)
		}
		if _, err := cfg.MigrateDeploymentEnvironmentFile(ctx, plan.Fingerprint); err != nil {
			t.Fatal(err)
		}
		cfg = start()
		if cfg.Env.Get("MYSQL_HOST") != "fixture-db" || cfg.Env.Get(config.KeyLLMAPIKey) != secret || cfg.Env.Get(config.KeyLLMModel) != "legacy" {
			t.Fatal("the trimmed environment did not boot with the previous settings")
		}
		next := "approved"
		if err := cfg.SaveDeploymentSettings(ctx, 1, map[string]*string{config.KeyLLMModel: &next}); err != nil {
			t.Fatal(err)
		}
		if cfg := start(); cfg.Env.Get(config.KeyLLMModel) != "legacy" {
			t.Fatal("saved settings became active before confirmation")
		}
		if n, err := cfg.ActivateDeploymentSettings(ctx, 2); err != nil || n != 2 {
			t.Fatalf("activation revision %d: %v", n, err)
		}
		if cfg := start(); cfg.Env.Get(config.KeyLLMModel) != next {
			t.Fatal("the approved deployment configuration was not reused on boot")
		}
	})
	t.Run("merchant environment", func(t *testing.T) {
		ctx := t.Context()
		dir := t.TempDir()
		envPath := filepath.Join(dir, ".env")
		const originalKey = "synthetic-original-merchant-key"
		const originalSigning = "synthetic-original-signing-key"
		const newSigning = "synthetic-next-signing-key"
		const legacy = "MYSQL_HOST=fixture-db\nSTRIPE_SECRET_KEY=" + originalKey + "\nSTRIPE_WEBHOOK_SECRET=" + originalSigning +
			"\nSTRIPE_RETURN_URL=https://console.example/billing\n"
		if err := os.WriteFile(envPath, []byte(legacy), 0600); err != nil {
			t.Fatal(err)
		}
		keys, err := KeyRing(a, true)
		if err != nil {
			t.Fatal(err)
		}
		legacyStore := NewDeploymentEnvironment(pdb.Scoped(), keys, database.DialectMySQL)
		merchantStore := NewMerchantEnvironment(pdb.Scoped(), keys, database.DialectMySQL)
		start := func(merchant bool) *config.Config {
			t.Helper()
			cfg := config.New(envPath, filepath.Join(dir, "config.json"))
			detach, err := cfg.AttachDeploymentEnvironment(ctx, legacyStore)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(detach)
			if merchant {
				detach, err := cfg.AttachMerchantEnvironment(ctx, merchantStore)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(detach)
			}
			return cfg
		}
		cfg := start(true)
		before, ok, err := legacyStore.ReadAfter(ctx, 0)
		if err != nil || !ok {
			t.Fatal("original deployment document is missing", err)
		}
		state, err := cfg.GetMerchantSettings(ctx)
		if err != nil || state.Version != 1 || state.AppliedVersion != 1 || state.Pending || cfg.Env.Get("STRIPE_SECRET_KEY") != originalKey {
			t.Fatal("existing merchant settings did not import into the active snapshot", err)
		}
		var masked bool
		for _, item := range state.Settings {
			if item.Key == "STRIPE_SECRET_KEY" {
				masked = item.Secret && item.Set && item.Value == nil
			}
		}
		if !masked {
			t.Fatal("merchant key was not masked")
		}
		var encrypted string
		if err := db.QueryRowContext(ctx, `SELECT payload FROM tenant_configs WHERE tenant_id=? AND namespace=?`, tenant.DefaultTenantID, merchantEnvironmentNamespace).Scan(&encrypted); err != nil || encrypted == "" || strings.Contains(encrypted, originalKey) {
			t.Fatal("merchant document was not encrypted", err)
		}
		notMerchant, invalidMode, invalidStars := "some-host", "production", `{"free":{"1":1}}`
		for key, val := range map[string]*string{"MYSQL_HOST": &notMerchant, "PADDLE_ENVIRONMENT": &invalidMode, "TELEGRAM_STARS_PLAN_PRICES": &invalidStars} {
			if err := cfg.SaveMerchantSettings(ctx, 1, map[string]*string{key: val}); !errors.Is(err, config.ErrDeploymentEnvironmentInput) {
				t.Fatalf("merchant edit should reject %s: %v", key, err)
			}
		}
		if err := cfg.SaveMerchantSettings(ctx, 1, map[string]*string{"STRIPE_WEBHOOK_SECRET": nil}); err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.ActivateMerchantSettings(ctx, 2); !errors.Is(err, config.ErrDeploymentEnvironmentInput) {
			t.Fatalf("an incomplete Stripe group cannot become active: %v", err)
		}
		next := newSigning
		if err := cfg.SaveMerchantSettings(ctx, 2, map[string]*string{"STRIPE_WEBHOOK_SECRET": &next}); err != nil {
			t.Fatal(err)
		}
		if cfg.Env.Get("STRIPE_WEBHOOK_SECRET") != originalSigning || start(true).Env.Get("STRIPE_WEBHOOK_SECRET") != originalSigning {
			t.Fatal("draft merchant settings leaked into the active snapshot")
		}
		if version, err := cfg.ActivateMerchantSettings(ctx, 3); err != nil || version != 2 {
			t.Fatal("could not activate merchant settings", err)
		}
		if cfg.Env.Get("STRIPE_WEBHOOK_SECRET") != originalSigning || start(true).Env.Get("STRIPE_WEBHOOK_SECRET") != next || start(false).Env.Get("STRIPE_WEBHOOK_SECRET") != originalSigning {
			t.Fatal("activation did not preserve per-process snapshots or rollback settings")
		}
		if err := cfg.SaveMerchantSettings(ctx, 4, map[string]*string{"STRIPE_SECRET_KEY": nil, "STRIPE_WEBHOOK_SECRET": nil, "STRIPE_RETURN_URL": nil}); err != nil {
			t.Fatal(err)
		}
		if version, err := cfg.ActivateMerchantSettings(ctx, 5); err != nil || version != 3 {
			t.Fatal("clearing all merchant fields should disable Stripe", err)
		}
		if val, ok := start(true).Env.Lookup("STRIPE_SECRET_KEY"); ok || val != "" {
			t.Fatal("cleared merchant settings were imported again from the rollback file")
		}
		after, ok, err := legacyStore.ReadAfter(ctx, 0)
		current, readErr := os.ReadFile(envPath)
		if err != nil || !ok || after.Version != before.Version || !bytes.Equal(after.Payload, before.Payload) || readErr != nil || string(current) != legacy {
			t.Fatal("merchant settings changed the original encrypted document or boot file")
		}
	})
	if got := b.RawSnapshot()["integration_private_key"]; got != "synthetic-secret-value" {
		t.Fatal("missing decrypted settings")
	}
	var wg sync.WaitGroup
	var updateErr = make(chan error, 24)
	for i := range 24 {
		client := a
		if i%2 != 0 {
			client = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			updateErr <- client.UpdateConfig(func(doc map[string]any) error {
				n, err := strconv.Atoi(doc["counter"].(json.Number).String())
				if err != nil {
					return err
				}
				doc["counter"] = n + 1
				return nil
			})
		}()
	}
	wg.Wait()
	close(updateErr)
	for err := range updateErr {
		if err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		if a.RawSnapshot()["counter"].(json.Number).String() == "24" && b.RawSnapshot()["counter"].(json.Number).String() == "24" {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	for _, cfg := range []*config.Config{a, b} {
		if n := cfg.RawSnapshot()["counter"].(json.Number).String(); n != "24" {
			t.Fatalf("lost a committed change: %s", n)
		}
	}
	bad := errors.New("abort")
	if err = a.UpdateConfig(func(doc map[string]any) error { doc["counter"] = 99; return bad }); !errors.Is(err, bad) {
		t.Fatal(err)
	}
	var payload, version string
	if err = db.QueryRow("SELECT payload,CAST(version AS CHAR) FROM tenant_configs WHERE tenant_id=? AND namespace=?", tenant.DefaultTenantID, runtimeNamespace).Scan(&payload, &version); err != nil || strings.Contains(payload, "synthetic-secret-value") || version != "25" {
		t.Fatalf("sealed state, version %s: %v", version, err)
	}
	var history int
	if err = db.QueryRow("SELECT COUNT(*) FROM runtime_config_history WHERE tenant_id=? AND namespace=?", tenant.DefaultTenantID, runtimeNamespace).Scan(&history); err != nil || history != 20 {
		t.Fatal(history, err)
	}
	file, err := os.ReadFile(a.ConfigPath())
	if err != nil || !bytes.Equal(file, []byte(seed)) {
		t.Fatal("import file modified", err)
	}
	out := filepath.Join(t.TempDir(), "rollback.json")
	if err := Maintain(context.Background(), a, pdb, out); err != nil {
		t.Fatal(err)
	}
	if err := Maintain(context.Background(), a, pdb, out); err == nil {
		t.Fatal("rollback export replaced an existing file")
	}
	const oldState = `{"@channel":"2026-01-01T03:00:00Z","@keep_channel":"2026-01-01T03:00:00","42":{
		"time":"2026-01-02 04:05:06","report_message_ids":[31,32],
		"poll_message_ids":[33],"button_message_ids":[34]
	}}`
	const oldPollState = `{"https://t.me/legacy_channel":{"31":{
		"poll_message_id":33,"button_message_id":34,"summary_text":"Imported summary","channel_name":"Legacy channel",
		"timestamp":"2026-01-02T04:05:06+00:00","vote_count":2,"voters":[101,102],"discussion_forward_msg_id":35
	}}}`
	seedPath := filepath.Join(a.DataDirectory(), ".last_summary_time.json")
	if err := os.WriteFile(seedPath, []byte(oldState), 0600); err != nil {
		t.Fatal(err)
	}
	pollSeedPath := filepath.Join(a.DataDirectory(), ".poll_regenerations.json")
	if err := os.WriteFile(pollSeedPath, []byte(oldPollState), 0600); err != nil {
		t.Fatal(err)
	}
	ss, ps, err := StateDocuments(t.Context(), a, pdb, database.DialectMySQL)
	if err != nil {
		t.Fatal(err)
	}
	checkProjected := func(key, want string) {
		t.Helper()
		var projected string
		if err := db.QueryRow(`SELECT DATE_FORMAT(last_summary_at,'%Y-%m-%d %H:%i:%s')
			FROM summary_watermarks WHERE tenant_id=? AND channel_key=?`, tenant.DefaultTenantID, key).
			Scan(&projected); err != nil || projected != want {
			t.Fatalf("legacy summary watermark %s: %q, want %q, error %v", key, projected, want, err)
		}
	}
	checkProjected("42", "2026-01-02 04:05:06")
	checkProjected("@keep_channel", "2026-01-01 03:00:00")
	if _, err := db.Exec("DELETE FROM summary_watermarks WHERE tenant_id=? AND channel_key=?", tenant.DefaultTenantID, "42"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE summary_watermarks SET last_summary_at=? WHERE tenant_id=? AND channel_key=?",
		"2026-01-03 03:00:00", tenant.DefaultTenantID, "@keep_channel"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.DataDirectory(), ".last_summary_time.json"),
		[]byte(`{"42":"2026-01-01 00:00:00"}`), 0600); err != nil {
		t.Fatal(err)
	}
	ss2, ps2, err := StateDocuments(t.Context(), b, pdb, database.DialectMySQL)
	if err != nil {
		t.Fatal(err)
	}
	checkProjected("42", "2026-01-02 04:05:06")
	checkProjected("@keep_channel", "2026-01-03 03:00:00")
	times := summary.NewTimeManager(seedPath).WithSharedState(ss)
	mirror := summary.NewTimeManager(filepath.Join(b.DataDirectory(), "unused")).WithSharedState(ss2)
	imported, found, err := mirror.LoadChannel("42")
	importedAt := time.Date(2026, 1, 2, 4, 5, 6, 0, time.UTC)
	if err != nil || !found || !imported.Time.Equal(importedAt) ||
		!slices.Equal(imported.SummaryMessageIDs, []int{31, 32}) ||
		!slices.Equal(imported.PollMessageIDs, []int{33}) || !slices.Equal(imported.ButtonMessageIDs, []int{34}) {
		t.Fatalf("legacy summary state: %+v, %t, %v", imported, found, err)
	}
	saved := time.Date(2026, 11, 12, 4, 0, 0, 0, time.UTC)
	if err := times.SaveChannel("@testchannel", summary.ChannelSummaryState{Time: saved, SummaryMessageIDs: []int{1, 2}}); err != nil {
		t.Fatal(err)
	}
	st, found, err := mirror.LoadChannel("@testchannel")
	if err != nil || !found || !st.Time.Equal(saved) || len(st.SummaryMessageIDs) != 2 {
		t.Fatal("shared watermark", found, err)
	}
	if old, err := os.ReadFile(seedPath); err != nil || string(old) != oldState {
		t.Fatal("old state file changed")
	}
	one, two := poll.NewRegenStore("").WithSharedState(ps), poll.NewRegenStore("").WithSharedState(ps2)
	checkImportedPoll := func(store *poll.RegenStore) {
		t.Helper()
		record, ok := store.Get("https://t.me/legacy_channel", 31)
		if !ok || record.PollMessageID != 33 || record.ButtonMessageID == nil || *record.ButtonMessageID != 34 ||
			record.DiscussionForwardMsgID == nil || *record.DiscussionForwardMsgID != 35 ||
			record.VoteCount != 2 || !slices.Equal(record.Voters, []int64{101, 102}) {
			t.Fatalf("legacy poll regeneration state: %+v, %t", record, ok)
		}
	}
	checkImportedPoll(two)
	if err := one.Add("@testchannel", 9, poll.RegenRecord{}); err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			writer := one
			if i%2 > 0 {
				writer = two
			}
			ok, _, dupe := writer.IncrementVote("@testchannel", 9, int64(i+100))
			if !ok || dupe {
				t.Error("vote lost")
			}
		}()
	}
	wg.Wait()
	rec, ok := one.Get("@testchannel", 9)
	if !ok || rec.VoteCount != 12 {
		t.Fatalf("unexpected votes: %+v", rec)
	}
	if ok, count, dupe := two.IncrementVote("@testchannel", 9, 100); ok || count != 12 || !dupe {
		t.Fatal("duplicate vote", ok, count, dupe)
	}
	exportDir := filepath.Join(t.TempDir(), "full")
	if err := ExportDeployment(t.Context(), a, pdb, exportDir); err != nil {
		t.Fatal(err)
	}
	recovered, ok := poll.NewRegenStore(filepath.Join(exportDir, ".poll_regenerations.json")).Get("@testchannel", 9)
	if !ok || recovered.VoteCount != 12 {
		t.Fatal("old file reader could not recover votes")
	}
	checkImportedPoll(poll.NewRegenStore(filepath.Join(exportDir, ".poll_regenerations.json")))
	if old, err := os.ReadFile(pollSeedPath); err != nil || string(old) != oldPollState {
		t.Fatal("old poll state file changed", err)
	}
	if _, err := times.ClearAll(); err != nil {
		t.Fatal(err)
	}
	var nwatermark int
	if err := db.QueryRow("SELECT COUNT(*) FROM summary_watermarks WHERE tenant_id=?", tenant.DefaultTenantID).Scan(&nwatermark); err != nil || nwatermark != 0 {
		t.Fatal("stale normalized watermark", err)
	}

	// A controller without Redis still shares authentication capacity through
	// MySQL. Two gate instances must not each grant their own quota.
	sqlA := sharedcache.RateGate(nil, db, true)
	sqlB := sharedcache.RateGate(nil, db, true)
	var limits = make(chan bool, 12)
	for i := range 12 {
		gate := sqlA
		if i%2 != 0 {
			gate = sqlB
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			allowed, e := gate.Allow(t.Context(), "fixture", "same-client", 4, time.Minute)
			if e != nil {
				t.Error(e)
			}
			limits <- allowed
		}()
	}
	wg.Wait()
	close(limits)
	admitted := 0
	for allowed := range limits {
		if allowed {
			admitted++
		}
	}
	if admitted != 4 {
		t.Fatalf("shared SQL gate admitted %d", admitted)
	}

	if err := Restore(t.Context(), a, pdb, 24, 24); !errors.Is(err, ErrConfigVersion) {
		t.Fatal("stale restore", err)
	}
	if err := Restore(t.Context(), a, pdb, 24, 25); err != nil {
		t.Fatal(err)
	}
	if err := b.RefreshDocument(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := b.RawSnapshot()["counter"].(json.Number).String(); got != "23" {
		t.Fatal("restored wrong revision", got)
	}

	t.Run("shared prompts and legacy export", func(t *testing.T) {
		ctx := t.Context()
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(a.UpdateConfig(func(doc map[string]any) error {
			doc["qa_bot_persona"] = "original persona override"
			return nil
		}))
		original := makeConfig("{}")
		files := map[config.PromptType]string{
			config.PromptSummary: "original summary",
			config.PromptPoll:    "original poll",
			config.PromptQA:      "file persona with lower precedence",
		}
		for kind, content := range files {
			path, err := original.PromptFilePath(kind)
			must(err)
			must(os.WriteFile(path, []byte(content), 0600))
		}
		detach, err := Attach(ctx, original, pdb, database.DialectMySQL, cache)
		must(err)
		defer detach()
		must(b.RefreshDocument(ctx))
		assertPrompt := func(c *config.Config, kind config.PromptType, want string) {
			t.Helper()
			got, err := c.GetPrompt(kind)
			if err != nil || got != want {
				t.Fatalf("prompt %s mismatch: %v", kind, err)
			}
		}
		assertPrompt(b, config.PromptSummary, "original summary")
		assertPrompt(b, config.PromptPoll, "original poll")
		assertPrompt(b, config.PromptQA, "original persona override")
		if b.Persona() != "original persona override" {
			t.Fatal("runtime persona changed during import")
		}
		updated := make(chan error, 2)
		go func() { updated <- original.SavePrompt(config.PromptSummary, "updated shared summary") }()
		go func() { updated <- b.SavePrompt(config.PromptQA, "updated shared persona") }()
		for range 2 {
			must(<-updated)
		}
		must(a.RefreshDocument(ctx))
		assertPrompt(a, config.PromptSummary, "updated shared summary")
		assertPrompt(a, config.PromptQA, "updated shared persona")
		if a.Persona() != "updated shared persona" {
			t.Fatal("assistant still used an old persona source")
		}
		must(b.ResetPrompt(config.PromptPoll))
		path, err := original.PromptFilePath(config.PromptPoll)
		must(err)
		oldFile, err := os.ReadFile(path)
		must(err)
		if string(oldFile) != files[config.PromptPoll] {
			t.Fatal("migration wrote to a legacy prompt file")
		}
		detach()
		detachAgain, err := Attach(ctx, original, pdb, database.DialectMySQL, cache)
		must(err)
		defer detachAgain()
		assertPrompt(original, config.PromptPoll, config.DefaultPollPrompt())
		assertPrompt(original, config.PromptQA, "updated shared persona")

		rollback := filepath.Join(t.TempDir(), "rollback")
		must(ExportDeployment(ctx, original, pdb, rollback))
		legacyEnv := filepath.Join(rollback, ".env")
		must(os.WriteFile(legacyEnv, []byte("SAKURA_DEPLOY_MODE=self_hosted\nQA_BOT_PERSONA=old environment persona\n"), 0600))
		oldReader := config.New(legacyEnv, filepath.Join(rollback, "config.json"))
		must(oldReader.Init())
		assertPrompt(oldReader, config.PromptSummary, "updated shared summary")
		assertPrompt(oldReader, config.PromptPoll, config.DefaultPollPrompt())
		if oldReader.Persona() != "updated shared persona" {
			t.Fatal("legacy reader did not recover the effective persona")
		}
	})

	t.Run("unified AI retires deployment drafts", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), ".env")
		settings := "SAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nSAKURA_MASTER_KEK=" + strings.Repeat("ae", 32) + "\n"
		if err := os.WriteFile(path, []byte(settings), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := config.New(path, filepath.Join(filepath.Dir(path), "config.json"))
		keys, err := KeyRing(cfg, true)
		if err != nil {
			t.Fatal(err)
		}
		store := NewDeploymentEnvironment(pdb.Scoped(), keys, database.DialectMySQL)
		detachEnv, err := cfg.AttachDeploymentEnvironment(ctx, store)
		if err != nil {
			t.Fatal(err)
		}
		draft := "unapproved-deployment-model"
		state, err := cfg.GetDeploymentSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.SaveDeploymentSettings(ctx, state.Version, map[string]*string{config.KeyLLMModel: &draft}); err != nil {
			t.Fatal(err)
		}
		detachEnv()
		if err := a.UpdateConfig(func(doc map[string]any) error {
			doc["model"] = "approved-runtime-model"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		detach, err := Attach(ctx, cfg, pdb, database.DialectMySQL, cache)
		if err != nil {
			t.Fatal(err)
		}
		defer detach()
		if cfg.EffectiveAIConfig("summary").Model != "approved-runtime-model" {
			t.Fatal("the staged deployment model displaced the approved default")
		}
		state, err = cfg.GetDeploymentSettings(ctx)
		if err != nil || state.Pending || len(state.Settings) != 3 {
			t.Fatalf("unexpected deployment settings after import: %+v (%v)", state, err)
		}
		if err := cfg.SaveDeploymentSettings(ctx, state.Version, map[string]*string{config.KeyLLMModel: &draft}); !errors.Is(err, config.ErrDeploymentEnvironmentInput) {
			t.Fatalf("deployment settings still accepted the old model key: %v", err)
		}
		var history int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM runtime_config_history WHERE tenant_id=? AND namespace=? AND version=?", tenant.DefaultTenantID, deploymentEnvironmentNamespace, state.Version-1).Scan(&history); err != nil || history != 1 {
			t.Fatalf("previous draft was not retained in encrypted history: %d (%v)", history, err)
		}
	})
}
