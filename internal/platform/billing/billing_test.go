// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package billing

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

//go:embed testdata/recurring_sqlite.sql
var recurringDDL string

func TestOriginalPlatformOwnerForwardingAdmission(t *testing.T) {
	pdb, svc := openBillingTestDB(t)
	raw := pdb.Raw()
	if _, err := raw.Exec(`CREATE TABLE tenants (id TEXT PRIMARY KEY,status TEXT NOT NULL);
		CREATE TABLE forwarding_rules (tenant_id TEXT NOT NULL, replaced_by TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	const other = "00000000000070008000000000000003"
	for _, id := range []string{tenant.DefaultTenantID, other} {
		if _, err := raw.Exec(`INSERT INTO tenants VALUES(?,'active')`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`INSERT INTO forwarding_rules(tenant_id) VALUES(?),(?),(?)`, id, id, id); err != nil {
			t.Fatal(err)
		}
	}
	check := func(tid, role string, inPlace bool) error {
		ctx := tenant.WithContext(t.Context(), tenant.Context{
			TenantID: tid, ActorID: "fixture-owner", Roles: []string{role},
		})
		return pdb.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
			if inPlace {
				return svc.AdmitInPlaceForwardingRule(ctx, tx)
			}
			return svc.AdmitForwardingRule(ctx, tx)
		})
	}
	if err := check(tenant.DefaultTenantID, tenant.RolePlatformOwner, true); err != nil {
		t.Fatalf("original platform owner was limited: %v", err)
	}
	for _, tc := range []struct {
		tid, role string
		inPlace   bool
	}{
		{tenant.DefaultTenantID, tenant.RoleTenantAdmin, true},
		{other, tenant.RolePlatformOwner, true},
		{tenant.DefaultTenantID, tenant.RolePlatformOwner, false},
	} {
		if err := check(tc.tid, tc.role, tc.inPlace); !errors.Is(err, ErrEntitlementExceeded) {
			t.Fatalf("plan admission did not remain in force for %+v: %v", tc, err)
		}
	}
	if _, err := raw.Exec(`UPDATE tenants SET status='suspended' WHERE id=?`, tenant.DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	if err := check(tenant.DefaultTenantID, tenant.RolePlatformOwner, true); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("inactive tenant could create forwarding rules: %v", err)
	}
}

func openBillingTestDB(t *testing.T) (*database.PlatformDB, *Service) {
	t.Helper()
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec(recurringDDL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	stmts := []string{
		`CREATE TABLE plans (
			code TEXT PRIMARY KEY, name TEXT NOT NULL, monthly_price_micros INTEGER NOT NULL,
			monthly_grant_micros INTEGER NOT NULL, grace_period_days INTEGER NOT NULL,
			entitlements TEXT NOT NULL, active BOOLEAN NOT NULL
		)`,
		`CREATE TABLE tenant_subscriptions (
			tenant_id TEXT PRIMARY KEY, plan_code TEXT NOT NULL, status TEXT NOT NULL,
			current_period_start TEXT NOT NULL, current_period_end TEXT NULL, grace_until TEXT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE billing_accounts (
			tenant_id TEXT PRIMARY KEY, available_balance_micros INTEGER NOT NULL,
			reserved_exposure_micros INTEGER NOT NULL, credit_limit_micros INTEGER NOT NULL,
			credit_tier TEXT NOT NULL, max_inflight_platform INTEGER NOT NULL,
			ai_enabled BOOLEAN NOT NULL, auto_topup_enabled BOOLEAN NOT NULL,
			auto_topup_threshold_micros INTEGER NOT NULL, auto_topup_amount_micros INTEGER NOT NULL,
			low_balance_alert_micros INTEGER NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE model_prices (
			id TEXT PRIMARY KEY, provider TEXT NOT NULL, model TEXT NOT NULL, price_version TEXT NOT NULL,
			input_micros_per_1m INTEGER NOT NULL, output_micros_per_1m INTEGER NOT NULL,
			cache_read_micros_per_1m INTEGER NOT NULL, cache_write_micros_per_1m INTEGER NOT NULL,
			reasoning_micros_per_1m INTEGER NOT NULL, min_reserve_micros INTEGER NOT NULL,
			context_window INTEGER NOT NULL, active BOOLEAN NOT NULL, created_at TEXT NOT NULL,
			UNIQUE(provider, model, price_version)
		)`,
		`CREATE TABLE billing_inference_calls (
			feature_code TEXT NOT NULL DEFAULT 'ai_completion',community_id TEXT NOT NULL DEFAULT '',managed_chat_id TEXT NOT NULL DEFAULT '',
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, actor_id TEXT NOT NULL, billing_mode TEXT NOT NULL,
			provider TEXT NOT NULL, model TEXT NOT NULL, price_json TEXT, usage_json TEXT,
			state TEXT NOT NULL, evidence_ref TEXT NOT NULL DEFAULT '', resolved_by TEXT NOT NULL DEFAULT '', decision TEXT NOT NULL DEFAULT '',
			retry_at TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE billing_exposures (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, idempotency_key TEXT NOT NULL,
			model TEXT NOT NULL, reserved_micros INTEGER NOT NULL, status TEXT NOT NULL,
			expires_at TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			UNIQUE(tenant_id, idempotency_key)
		)`,
		`CREATE TABLE ai_usage_records (
			managed_chat_id TEXT NOT NULL DEFAULT '',
			id INTEGER PRIMARY KEY AUTOINCREMENT, public_id TEXT NOT NULL UNIQUE,
			tenant_id TEXT NOT NULL, community_id TEXT NOT NULL, actor_user_id TEXT NOT NULL,
			feature_code TEXT NOT NULL, idempotency_key TEXT NOT NULL, billing_mode TEXT NOT NULL,
			provider TEXT NOT NULL, model TEXT NOT NULL, usage_source TEXT NOT NULL,
			input_tokens INTEGER NOT NULL, output_tokens INTEGER NOT NULL,
			cache_read_tokens INTEGER NOT NULL, cache_write_tokens INTEGER NOT NULL,
			reasoning_tokens INTEGER NOT NULL, image_tokens INTEGER NOT NULL, audio_tokens INTEGER NOT NULL,
			price_version TEXT NOT NULL, total_cost_micros INTEGER NOT NULL,
			settlement_status TEXT NOT NULL, created_at TEXT NOT NULL,
			UNIQUE(tenant_id, idempotency_key)
		)`,
		`CREATE TABLE usage_ledger (
			id INTEGER PRIMARY KEY AUTOINCREMENT, public_id TEXT NOT NULL UNIQUE,
			tenant_id TEXT NOT NULL, entry_type TEXT NOT NULL, amount_micros INTEGER NOT NULL,
			balance_after_micros INTEGER NOT NULL, idempotency_key TEXT NOT NULL,
			reference_id TEXT NOT NULL, note TEXT NOT NULL, created_at TEXT NOT NULL,
			UNIQUE(tenant_id, idempotency_key)
		)`,
		`CREATE TABLE payment_event_receipts (tenant_id TEXT NOT NULL, provider TEXT NOT NULL, event_id TEXT NOT NULL, order_id TEXT NOT NULL, PRIMARY KEY(provider,event_id))`,
		`CREATE TABLE payment_orders (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, provider TEXT NOT NULL,
			external_order_id TEXT NOT NULL, external_event_id TEXT NOT NULL,
			amount_micros INTEGER NOT NULL, currency TEXT NOT NULL,
			credits_micros INTEGER NOT NULL, status TEXT NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			UNIQUE(provider, external_order_id)
		)`,
		`CREATE TABLE ai_byok_credentials (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, name TEXT NOT NULL,
			provider TEXT NOT NULL, base_url TEXT NOT NULL, encrypted_api_key TEXT NOT NULL,
			key_hint TEXT NOT NULL, context_window INTEGER NOT NULL, enabled BOOLEAN NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			UNIQUE(tenant_id, name)
		)`,
	}
	for _, s := range stmts {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("建表失败: %v\nSQL: %s", err, s)
		}
	}
	for _, p := range DefaultPlans() {
		ent, _ := json.Marshal(p.Entitlements)
		if _, err := raw.Exec(`INSERT INTO plans (code, name, monthly_price_micros, monthly_grant_micros, grace_period_days, entitlements, active) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			p.Code, p.Name, p.MonthlyPriceMicros, p.MonthlyGrantMicros, p.GracePeriodDays, string(ent), p.Active); err != nil {
			t.Fatalf("种子套餐失败: %v", err)
		}
	}

	pdb := database.NewPlatformDB(raw)
	return pdb, NewService(pdb, database.DialectSQLite)
}

func TestLowBalance200ConcurrentAttackBlockedByExposureProtection(t *testing.T) {
	_, svc := openBillingTestDB(t)
	ctx := tenant.WithContext(context.Background(), tenant.Context{TenantID: "0000000000007000800000000000000a"})

	// 1. 默认 AI 关闭，必须显式启用（RFC §8.1）。
	if _, err := svc.AdmitAndReserve(ctx, AdmitRequest{IdempotencyKey: "k0", BillingMode: BillingModePlatform}); !errors.Is(err, ErrAIDisabled) {
		t.Fatalf("新租户 AI 默认必须关闭，got=%v", err)
	}
	enabled := true
	if _, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}

	// 2. 充值 $0.01（10,000 micros），单次软预占 $0.005（5,000 micros）-> 最多仅允许 2 笔并发在途！
	if _, _, err := svc.CreditTopUp(ctx, 10_000, LedgerTypeTopUp, "seed-cent", "ord-1", "test $0.01"); err != nil {
		t.Fatal(err)
	}

	// 3. 发起 200 并发请求刷穿攻击！
	const attackers = 200
	var admitted atomic.Int32
	var rejected atomic.Int32
	var wg sync.WaitGroup
	wg.Add(attackers)
	for i := 0; i < attackers; i++ {
		go func(idx int) {
			defer wg.Done()
			_, err := svc.AdmitAndReserve(ctx, AdmitRequest{
				IdempotencyKey:   fmt.Sprintf("attack-%d", idx),
				BillingMode:      BillingModePlatform,
				Model:            "deepseek-chat",
				MinReserveMicros: 5_000,
			})
			if err == nil {
				admitted.Add(1)
			} else if errors.Is(err, ErrInsufficientBalance) || errors.Is(err, ErrInflightLimitExceeded) {
				rejected.Add(1)
			} else {
				t.Errorf("未预期错误: %v", err)
			}
		}(i)
	}
	wg.Wait()

	if admitted.Load() != 2 || rejected.Load() != attackers-2 {
		t.Fatalf("$0.01 并发 200 请求攻击应仅放行 2 笔并拦截 198 笔，实际 admitted=%d rejected=%d", admitted.Load(), rejected.Load())
	}

	acc, err := svc.GetAccount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if acc.ReservedExposureMicros != 10_000 || acc.SpendableMicros() != 0 {
		t.Fatalf("在途敞口统计异常: %+v", acc)
	}
}

func TestExactSettlementDisconnectFallbackBYOKZeroFeeAndIdempotency(t *testing.T) {
	_, svc := openBillingTestDB(t)
	ctx := tenant.WithContext(context.Background(), tenant.Context{TenantID: "0000000000007000800000000000000b"})

	enabled := true
	if _, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.CreditTopUp(ctx, 1_000_000, LedgerTypeTopUp, "seed-1usd", "ord-2", "$1.00"); err != nil {
		t.Fatal(err)
	}

	price := ModelPrice{
		Provider:             "deepseek",
		Model:                "deepseek-r1",
		PriceVersion:         "v2026-11",
		InputMicrosPer1M:     500_000,   // $0.50 / 1M
		OutputMicrosPer1M:    2_000_000, // $2.00 / 1M
		CacheReadMicrosPer1M: 100_000,   // $0.10 / 1M
		ReasoningMicrosPer1M: 2_000_000,
		MinReserveMicros:     5_000,
	}

	// 1. 断流兜底估算落账（estimated_fallback），绝不漏记坏账，且重复结算幂等不二次扣款！
	if _, err := svc.AdmitAndReserve(ctx, AdmitRequest{IdempotencyKey: "req-disconnect-1", BillingMode: BillingModePlatform, Model: price.Model, MinReserveMicros: price.MinReserveMicros}); err != nil {
		t.Fatal(err)
	}
	fallbackUsage := llm.EstimateUsageFromCounts(3000, 1500, 600)
	res1, err := svc.SettleUsage(ctx, SettleRequest{
		IdempotencyKey: "req-disconnect-1",
		FeatureCode:    "summary",
		BillingMode:    BillingModePlatform,
		Provider:       price.Provider,
		Model:          price.Model,
		Price:          price,
		Usage:          fallbackUsage,
	})
	if err != nil {
		t.Fatalf("断流估算结算失败: %v", err)
	}
	if res1.TotalCostMicros <= 0 || res1.AlreadySettled {
		t.Fatalf("断流估算应产生真实扣费: %+v", res1)
	}
	// 重复重放同一结算请求 -> 幂等返回且余额不二次扣减！
	resDup, err := svc.SettleUsage(ctx, SettleRequest{
		IdempotencyKey: "req-disconnect-1",
		FeatureCode:    "summary",
		BillingMode:    BillingModePlatform,
		Provider:       price.Provider,
		Model:          price.Model,
		Price:          price,
		Usage:          fallbackUsage,
	})
	if err != nil || !resDup.AlreadySettled || resDup.BalanceAfterMicros != res1.BalanceAfterMicros {
		t.Fatalf("重复结算必须幂等不二次扣款: res1=%+v resDup=%+v err=%v", res1, resDup, err)
	}

	// 2. BYOK 零平台 Token 收费（即便余额清零或超大长输出也不扣 Credits）。
	resBYOK, err := svc.SettleUsage(ctx, SettleRequest{
		IdempotencyKey: "req-byok-long-output",
		FeatureCode:    "qa_assistant",
		BillingMode:    BillingModeBYOK,
		Provider:       "openai",
		Model:          "gpt-5",
		Price:          price,
		Usage:          llm.Usage{PromptTokens: 100_000, CompletionTokens: 32_000, TotalTokens: 132_000, Source: llm.UsageSourceProvider},
	})
	if err != nil || resBYOK.TotalCostMicros != 0 || resBYOK.BalanceAfterMicros != res1.BalanceAfterMicros {
		t.Fatalf("BYOK 必须零平台 Token 收费: %+v err=%v", resBYOK, err)
	}
}

func TestPaymentWebhookIdempotencyAndGracePeriodReadOnlyDowngrade(t *testing.T) {
	_, svc := openBillingTestDB(t)
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	tenantID := "0000000000007000800000000000000c"
	ctx := tenant.WithContext(context.Background(), tenant.Context{TenantID: tenantID})

	// 1. 支付网关签名校验与幂等入账（重复回调绝不重复发币）。
	router := NewPaymentRouter(svc)
	stripeProv := NewHMACPaymentProvider(PaymentProviderStripe, "whsec_test_123456")
	router.Register(stripeProv)

	payload := []byte(fmt.Sprintf(`{"external_order_id":"cs_live_001","external_event_id":"evt_001","tenant_id":%q,"amount_micros":9900000,"currency":"USD","credits_micros":9900000}`, tenantID))
	sig := stripeProv.ComputeSignature(payload)

	if _, err := router.HandleWebhook(context.Background(), PaymentProviderStripe, payload, "bad-sig"); !errors.Is(err, ErrInvalidPaymentSignature) {
		t.Fatalf("错误签名必须拒绝，got=%v", err)
	}
	if _, err := router.HandleWebhook(ctx, PaymentProviderStripe, payload, sig); !errors.Is(err, ErrPaymentOrderNotFound) {
		t.Fatalf("未登记订单: %v", err)
	}
	if _, err := router.RecordOrder(ctx, PaymentProviderStripe, "cs_live_001", 9_900_000); err != nil {
		t.Fatal(err)
	}
	r1, err := router.HandleWebhook(context.Background(), PaymentProviderStripe, payload, sig)
	if err != nil || r1.AlreadyProcessed || r1.BalanceAfterMicros != 9_900_000 {
		t.Fatalf("首次支付回调入账异常: r1=%+v err=%v", r1, err)
	}
	r2, err := router.HandleWebhook(context.Background(), PaymentProviderStripe, payload, sig)
	if err != nil || !r2.AlreadyProcessed || r2.BalanceAfterMicros != 9_900_000 {
		t.Fatalf("重复支付回调必须幂等不二次发币: r2=%+v err=%v", r2, err)
	}

	// 2. 订阅 Pro 套餐并验证 7 天宽限期 & 超期后只读降级（历史数据保留不删库）。
	end := now.Add(30 * 24 * time.Hour)
	if _, err := svc.UpsertSubscription(ctx, "pro", now, &end); err != nil {
		t.Fatal(err)
	}
	// 有效期内允许 5 个社区与 Custom Bot。
	if err := svc.CheckResourceEntitlement(ctx, "communities", 5); err != nil {
		t.Fatalf("Pro 有效期内应允许 5 个社区: %v", err)
	}
	// 到期后第 3 天（7 天宽限期内）状态变为 grace_period，仍不中断已有业务。
	svc.nowFn = func() time.Time { return end.Add(3 * 24 * time.Hour) }
	subGrace, err := svc.GetSubscription(ctx)
	if err != nil || subGrace.Status != SubStatusGracePeriod {
		t.Fatalf("宽限期内应为 grace_period，got=%+v err=%v", subGrace, err)
	}
	if err := svc.CheckResourceEntitlement(ctx, "communities", 5); err != nil {
		t.Fatalf("宽限期内不应中断核心配额: %v", err)
	}
	// 到期后第 8 天（超出 7 天宽限期）进入 downgraded_readonly，超出免费版配额写入被拒，历史数据保留。
	svc.nowFn = func() time.Time { return end.Add(8 * 24 * time.Hour) }
	subDown, err := svc.GetSubscription(ctx)
	if err != nil || subDown.Status != SubStatusDowngradedReadOnly {
		t.Fatalf("超宽限期应进入 downgraded_readonly，got=%+v err=%v", subDown, err)
	}
	if err := svc.CheckResourceEntitlement(ctx, "communities", 2); !errors.Is(err, ErrSubscriptionReadOnly) {
		t.Fatalf("超宽限期超出免费额度的写入应返回 ErrSubscriptionReadOnly，got=%v", err)
	}
	if err := svc.CheckResourceEntitlement(ctx, "communities", 1); err != nil {
		t.Fatalf("免费版额度内基础能力仍应可用: %v", err)
	}
}

func TestBYOKVaultEncryptionIsolationAndModeSSRF(t *testing.T) {
	pdb, _ := openBillingTestDB(t)
	var kek [32]byte
	_, _ = rand.Read(kek[:])
	keyRing, err := crypto.NewKeyRing("v1", map[string][32]byte{"v1": kek})
	if err != nil {
		t.Fatal(err)
	}

	ctxA := tenant.WithContext(context.Background(), tenant.Context{TenantID: "0000000000007000800000000000000a"})
	ctxB := tenant.WithContext(context.Background(), tenant.Context{TenantID: "0000000000007000800000000000000b"})

	// 1. SaaS 模式拦截本地 Ollama，放行公网 HTTPS，且跨租户不可解密。
	saasVault := NewBYOKStore(pdb.Scoped(), keyRing, netpolicy.DeployModeSaaS)
	if _, err := saasVault.SaveCredential(ctxA, "local-ollama", "ollama", "http://127.0.0.1:11434/v1", "sk-local", 32768); err == nil {
		t.Fatalf("SaaS 模式必须阻断本地 Ollama BYOK 地址")
	}
	cred, err := saasVault.SaveCredential(ctxA, "openai-prod", "openai", "https://api.openai.com/v1", "sk-secret-key-99887766", 128000)
	if err != nil {
		t.Fatalf("SaaS 模式保存公网 BYOK 失败: %v", err)
	}
	if cred.KeyHint != "sk-s****7766" {
		t.Fatalf("脱敏提示格式不符: %q", cred.KeyHint)
	}
	_, plain, _, err := saasVault.ResolveDecryptedCredential(ctxA, cred.ID)
	if err != nil || plain != "sk-secret-key-99887766" {
		t.Fatalf("同租户解密失败: plain=%q err=%v", plain, err)
	}
	if _, _, _, err := saasVault.ResolveDecryptedCredential(ctxB, cred.ID); !errors.Is(err, ErrBYOKNotFound) {
		t.Fatalf("租户 B 不得读取或解密租户 A 的 BYOK 凭据，got=%v", err)
	}

	// 2. 自部署模式允许本地 Ollama 端点。
	selfVault := NewBYOKStore(pdb.Scoped(), keyRing, netpolicy.DeployModeSelfHosted)
	if _, err := selfVault.SaveCredential(ctxA, "ollama-home", "ollama", "http://127.0.0.1:11434/v1", "ollama-dummy-key", 65536); err == nil {
		t.Fatal("自部署的受邀租户只能使用公网端点")
	}
	home := tenant.WithContext(context.Background(), tenant.Context{TenantID: tenant.DefaultTenantID})
	if _, err := selfVault.SaveCredential(home, "ollama-home", "ollama", "http://127.0.0.1:11434/v1", "ollama-dummy-key", 65536); err != nil {
		t.Fatalf("自部署模式应允许本地 Ollama BYOK 端点: %v", err)
	}
}
