// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"database/sql"

	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/agentruntime"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-sql-driver/mysql"
)

type nativeApprovals struct{ tenant, actor string }

func (n nativeApprovals) TelegramDecision(_ context.Context, sender int64, ref, actor string, decision *bool) (agentruntime.TelegramApproval, error) {
	if sender != 55 || ref != "approval" {
		return agentruntime.TelegramApproval{}, agentruntime.ErrDenied
	}
	return agentruntime.TelegramApproval{TenantID: n.tenant, Actor: n.actor}, nil
}

func (n nativeApprovals) TelegramDecisionWithReceipt(context.Context, int64, string, string, bool, func(context.Context, *database.TenantTx) error) (agentruntime.TelegramApproval, error) {
	return agentruntime.TelegramApproval{}, agentruntime.ErrDenied
}
func TestMySQLInPlaceMainMTProtoRouting(t *testing.T) {
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN not configured")
	}
	dc, e := mysql.ParseDSN(dsn)
	if e != nil {
		t.Fatal(e)
	}
	dc.DBName = ""
	admin, e := sql.Open("mysql", dc.FormatDSN())
	if e != nil {
		t.Fatal(e)
	}
	defer admin.Close()
	name := "sakura_native_test_" + database.NewUUIDv7Hex()
	if _, e = admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4"); e != nil {
		t.Fatal(e)
	}
	defer func() {
		if _, e := admin.Exec("DROP DATABASE " + name); e != nil {
			t.Error(e)
		}
	}()
	dc.DBName = name
	db, e := sql.Open("mysql", dc.FormatDSN())
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	ctx := t.Context()
	runner, e := database.NewMigrationRunner(tenantstore.P0Migrations()...)
	if e != nil {
		t.Fatal(e)
	}
	runner.LockName = name
	if _, e = runner.Apply(ctx, db); e != nil {
		t.Fatal(e)
	}
	if again, e := runner.Apply(ctx, db); e != nil || len(again.Applied) != 0 {
		t.Fatalf("repeat migration %+v %v", again, e)
	}
	var calls atomic.Int32
	testAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(503) }))
	defer testAPI.Close()
	tmp := t.TempDir()
	env := filepath.Join(tmp, ".env")
	if e = os.WriteFile(env, []byte("TELEGRAM_BOT_TOKEN=123:fixture\nSAKURA_DEPLOY_MODE=saas\nSAKURA_IN_PLACE=true\nTELEGRAM_WEBHOOK_SECRET=old-secret\nTELEGRAM_WEBHOOK_PUBLIC_URL=https://fixture.test/webhooks/telegram/bot/main\n"), 0600); e != nil {
		t.Fatal(e)
	}
	cfg := config.New(env, filepath.Join(tmp, "config.json"))
	r, e := NewNativeMain(cfg, database.NewPlatformDB(db), database.DialectMySQL, tg.NewDirectBotAPI(tg.WithDirectBaseURL(testAPI.URL)), nil)
	if e != nil {
		t.Fatal(e)
	}
	if r.Handler != nil || r.publicURL != "" {
		t.Fatal("MTProto runtime must have no main webhook")
	}
	if e = originalwebhook.New(database.NewPlatformDB(db), 123, nil, originalwebhook.Policy{}).ActivateNative(ctx, nil); e != nil {
		t.Fatal(e)
	}
	started, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	if e = r.Run(started); e != nil {
		cancel()
		t.Fatal(e)
	}
	cancel()
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if e := db.QueryRow(query, args...).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	date := time.Now().Add(2 * time.Second)
	msg := func(chat int64, id int, bcast bool) *mtproto.IncomingMessage {
		return &mtproto.IncomingMessage{ChatID: chat, ID: id, IsBroadcast: bcast, IsSupergroup: !bcast, ChannelPTS: 4, SenderID: 55, Date: date, Text: "synthetic body"}
	}
	if e = r.NativeMessage(ctx, msg(-1001234567890, 3, true), false, false); e != nil {
		t.Fatal(e)
	}
	if e = r.NativeMessage(ctx, &mtproto.IncomingMessage{ChatID: 55, ID: 5, Date: date, IsPrivate: true, Text: "hello", SenderID: 55}, false, false); e != nil {
		t.Fatal(e)
	}
	if count("SELECT COUNT(*) FROM mtproto_ingress_receipts") != 0 {
		t.Fatal("unmanaged traffic retained")
	}
	mk := func(slug string) (context.Context, string) {
		own, com, e := r.repo.CreateTenant(ctx, slug, slug, "en-US", "UTC")
		if e != nil {
			t.Fatal(e)
		}
		return tenant.WithContext(ctx, tenant.Context{TenantID: own.ID, CommunityID: com.ID, ActorID: "fixture"}), com.ID
	}
	a, ca := mk("native-a")
	b, cb := mk("native-b")
	bind := func(c context.Context, com string, id int64, typ tenant.ChatType) *tenant.ManagedChat {
		x, e := r.repo.BindManagedChat(c, com, id, typ, "Fixture", "")
		if e != nil {
			t.Fatal(e)
		}
		return x
	}
	srcA := bind(a, ca, -1001234567890, tenant.ChatTypeChannel)
	dstA := bind(a, ca, -1001234567891, tenant.ChatTypeChannel)
	srcB := bind(b, cb, -1001234567892, tenant.ChatTypeChannel)
	dstB := bind(b, cb, -1001234567893, tenant.ChatTypeChannel)
	if e = r.NativeMessage(ctx, msg(srcA.TelegramChatID, 3, true), false, false); e != nil {
		t.Fatal(e)
	}
	if count("SELECT COUNT(*) FROM mtproto_ingress_receipts") != 0 {
		t.Fatal("no forwarding rule should produce no receipt")
	}
	rule := func(c context.Context, com string, src, dst *tenant.ManagedChat) distribution.Rule {
		v, e := r.distribution.Save(c, com, distribution.Rule{Source: src.ID, Target: dst.ID, Mode: "copy", Enabled: true, Edits: true, Delete: "mark"})
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	rA := rule(a, ca, srcA, dstA)
	rule(b, cb, srcB, dstB)
	for _, src := range []*tenant.ManagedChat{srcA, srcB, srcA} {
		if e = r.NativeMessage(ctx, msg(src.TelegramChatID, 3, true), false, false); e != nil {
			t.Fatal(e)
		}
	}
	if count("SELECT COUNT(*) FROM forward_message_mappings") != 2 || count("SELECT COUNT(*) FROM mtproto_ingress_receipts WHERE routed=TRUE") != 2 {
		t.Fatal("distinct peers collided or repeated messages duplicated")
	}
	if e = r.distribution.Remove(a, ca, rA.ID, rA.Revision); e != nil {
		t.Fatal(e)
	}
	if e = r.repo.RemoveManagedChat(a, ca, srcA.ID); e != nil {
		t.Fatal(e)
	}
	rebound := bind(b, cb, srcA.TelegramChatID, tenant.ChatTypeChannel)
	newRule := rule(b, cb, rebound, dstB)
	if e = r.NativeMessage(ctx, msg(rebound.TelegramChatID, 3, true), false, false); e != nil {
		t.Fatal(e)
	}
	if count("SELECT COUNT(*) FROM forward_message_mappings WHERE rule_id=?", newRule.ID) != 0 {
		t.Fatal("replayed event crossed ownership change")
	}

	grp := bind(a, ca, -1001234567894, tenant.ChatTypeSupergroup)
	_, e = r.guard.Configure(a, *grp, managedguard.Policy{Mode: "delete", Rules: []guard.GuardRule{{ID: "n-link", Target: "message", Kind: "keyword", Value: "synthetic", Action: "delete"}}})
	if e != nil {
		t.Fatal(e)
	}
	for range 2 {
		if e = r.NativeMessage(ctx, msg(grp.TelegramChatID, 3, false), false, true); e != nil {
			t.Fatal(e)
		}
	}
	if count("SELECT COUNT(*) FROM telegram_webhook_inbox WHERE account_id='main-native' AND kind='guard'") != 1 {
		t.Fatal("managed group not forwarded exactly once")
	}
	r.UseAgentApprovals(nativeApprovals{srcA.TenantID, "fixture"})
	start := &mtproto.IncomingMessage{ChatID: 55, ID: 7, Date: date, IsPrivate: true, SenderID: 55, Text: "/start ag_approval"}
	if e = r.NativeMessage(ctx, start, false, false); e != nil {
		t.Fatal(e)
	}
	ev := mtproto.CallbackEvent{ChatID: 55, QueryID: 151, MessageID: 99, SenderID: 55, Data: []byte("ag_y_approval")}
	fetch := func(context.Context, any, []int) ([]*mtproto.IncomingMessage, error) {
		return []*mtproto.IncomingMessage{{ChatID: 55, ID: 99, Date: date, IsPrivate: true, IsOut: true, SenderID: 123}}, nil
	}
	for range 2 {
		if e = r.NativeCallback(ctx, ev, fetch); e != nil {
			t.Fatal(e)
		}
	}
	if count("SELECT COUNT(*) FROM telegram_webhook_inbox WHERE kind IN ('agent_preview','agent_decision')") != 2 {
		t.Fatal("approval namespace was not routed exactly once")
	}
	if calls.Load() != 0 {
		t.Fatal("unexpected Bot API request during native routing")
	}
}
