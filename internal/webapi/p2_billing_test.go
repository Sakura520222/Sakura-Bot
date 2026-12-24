// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package webapi

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/netpolicy"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func openP2BillingServer(t *testing.T, deployMode netpolicy.DeployMode, setup ...func(*sql.DB)) (*Server, *billing.HMACPaymentProvider) {
	t.Helper()
	raw, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	recurring, err := os.ReadFile(filepath.Join("..", "platform", "billing", "testdata", "recurring_sqlite.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = raw.Exec(string(recurring)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	for _, ddl := range []string{
		`CREATE TABLE tenants (
			id TEXT PRIMARY KEY, slug TEXT UNIQUE NOT NULL, name TEXT NOT NULL,
			status TEXT NOT NULL, default_locale TEXT NOT NULL, timezone TEXT NOT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE platform_users (
			id TEXT PRIMARY KEY, username TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active', locale TEXT NOT NULL DEFAULT 'zh-CN',
			timezone TEXT NOT NULL DEFAULT 'UTC', is_platform_owner BOOLEAN NOT NULL DEFAULT FALSE,
			mfa_enabled BOOLEAN NOT NULL DEFAULT FALSE, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE user_identities (
			id TEXT PRIMARY KEY, user_id TEXT NOT NULL, provider TEXT NOT NULL,
			subject TEXT NOT NULL, secret_hash TEXT NOT NULL DEFAULT '', metadata TEXT NULL,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			UNIQUE(provider, subject)
		)`,
		`CREATE TABLE auth_sessions (
			id TEXT PRIMARY KEY, user_id TEXT NOT NULL, tenant_id TEXT NOT NULL,
			access_hash TEXT NOT NULL UNIQUE, refresh_hash TEXT NOT NULL UNIQUE, csrf_token TEXT NOT NULL,
			client_ip TEXT NOT NULL DEFAULT '', user_agent TEXT NOT NULL DEFAULT '',
			access_until TEXT NOT NULL, refresh_until TEXT NOT NULL, revoked_at TEXT NULL, created_at TEXT NOT NULL
		)`,
		sqliteOperationAuditDDL,
		`CREATE TABLE tenant_members (
			tenant_id TEXT NOT NULL, user_id TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'member',
			status TEXT NOT NULL DEFAULT 'active', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, user_id)
		)`,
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
			id TEXT PRIMARY KEY, provider TEXT, model TEXT, price_version TEXT, input_micros_per_1m INTEGER,
			output_micros_per_1m INTEGER, cache_read_micros_per_1m INTEGER, cache_write_micros_per_1m INTEGER,
			reasoning_micros_per_1m INTEGER, min_reserve_micros INTEGER, context_window INTEGER, active BOOLEAN,
			created_at TEXT NOT NULL, UNIQUE(provider, model, price_version)
		)`,
		`CREATE TABLE model_price_saves (
			provider TEXT NOT NULL, model TEXT NOT NULL, save_key TEXT NOT NULL,
			snapshot_id TEXT REFERENCES model_prices(id), PRIMARY KEY (provider,model,save_key)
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
		`INSERT INTO tenants (id, slug, name, status, default_locale, timezone, created_at, updated_at)
		 VALUES ('00000000000070008000000000000001', 'default', 'Default', 'active', 'zh-CN', 'UTC', '2026-01-01 00:00:00', '2026-01-01 00:00:00')`,
	} {
		if _, err := raw.Exec(ddl); err != nil {
			t.Fatalf("建表失败: %v", err)
		}
	}
	for _, p := range billing.DefaultPlans() {
		ent, _ := json.Marshal(p.Entitlements)
		_, _ = raw.Exec(`INSERT INTO plans (code, name, monthly_price_micros, monthly_grant_micros, grace_period_days, entitlements, active) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			p.Code, p.Name, p.MonthlyPriceMicros, p.MonthlyGrantMicros, p.GracePeriodDays, string(ent), p.Active)
	}

	pdb := database.NewPlatformDB(raw)
	for _, add := range setup {
		add(raw)
	}
	idSvc := identity.NewService(pdb, database.DialectSQLite)
	billSvc := billing.NewService(pdb, database.DialectSQLite)
	payRouter := billing.NewPaymentRouter(billSvc)
	stripeProv := billing.NewHMACPaymentProvider(billing.PaymentProviderStripe, "whsec_p2_secret")
	payRouter.Register(stripeProv)

	var kek [32]byte
	_, _ = rand.Read(kek[:])
	kr, _ := crypto.NewKeyRing("v1", map[string][32]byte{"v1": kek})
	byokVault := billing.NewBYOKStore(pdb.Scoped(), kr, deployMode)

	cfg := newTestConfigWithEnv(t, "TELEGRAM_BOT_TOKEN=123456:tok\nSESSION_SIGNING_KEY=p2-sign\nSAKURA_DEPLOY_MODE="+string(deployMode)+"\n")
	srv := New(Deps{
		Config:   cfg,
		Identity: idSvc,
		Billing:  billSvc,
		Payments: payRouter,
		BYOK:     byokVault,
	})
	return srv, stripeProv
}

func TestP2BillingAPIsBYOKSSRFAndPaymentWebhook(t *testing.T) {
	srv, stripeProv := openP2BillingServer(t, netpolicy.DeployModeSaaS)

	// 1. 公开 /api/v1/plans 返回 4 档套餐。
	plansRec := httptest.NewRecorder()
	srv.ServeHTTP(plansRec, httptest.NewRequest(http.MethodGet, "/api/v1/plans", nil))
	if plansRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/plans 期望 200，got=%d", plansRec.Code)
	}

	// 2. SaaS 模式禁用本地管理员自助初始化，平台所有者以管理 Token 登录换取会话 Cookie。
	setupReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", bytes.NewBufferString(`{"username":"owner","password":"OwnerStrong!2026"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	setupRec := httptest.NewRecorder()
	srv.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusForbidden {
		t.Fatalf("SaaS 模式下 /api/v1/auth/setup 必须返回 403，got=%d body=%s", setupRec.Code, setupRec.Body.String())
	}
	cookies := saasOwnerCookies(t, srv, "123456:tok")

	// 3. 支付 Webhook：错误签名 401；正确签名 200 幂等入账 $5.00；重放不二次入账。
	checkout := httptest.NewRequest(http.MethodPost, "/api/v1/billing/checkout", strings.NewReader(`{"provider":"stripe","amount_cents":500}`))
	checkout.Header.Set("Content-Type", "application/json")
	checkout.Header.Set("Idempotency-Key", "p2-checkout-test-88")
	for _, c := range cookies {
		checkout.AddCookie(c)
	}
	created := httptest.NewRecorder()
	srv.ServeHTTP(created, checkout)
	var quote struct{ Data billing.CheckoutOrder }
	if created.Code != http.StatusCreated || json.Unmarshal(created.Body.Bytes(), &quote) != nil || quote.Data.ExternalID == "" {
		t.Fatalf("create checkout: %d %s", created.Code, created.Body)
	}
	payPayload := []byte(fmt.Sprintf(`{"external_order_id":%q,"external_event_id":"evt_88","tenant_id":"ignored","amount_micros":5000000,"currency":"USD","credits_micros":999999999}`, quote.Data.ExternalID))
	badPay := httptest.NewRequest(http.MethodPost, "/api/v1/payments/webhook/stripe", bytes.NewReader(payPayload))
	badPay.Header.Set("X-Sakura-Signature", "invalid")
	badPayRec := httptest.NewRecorder()
	srv.ServeHTTP(badPayRec, badPay)
	if badPayRec.Code != http.StatusUnauthorized {
		t.Fatalf("错误支付签名应返回 401，got=%d", badPayRec.Code)
	}

	// Enable native Checkout while the preceding relay quote is still pending.
	stripeConfig := newTestConfigWithEnv(t, "PAYMENT_WEBHOOK_SECRET_STRIPE=whsec_p2_secret\nSTRIPE_SECRET_KEY=sk_fixture\nSTRIPE_WEBHOOK_SECRET=whsec_fixture\nSTRIPE_RETURN_URL=https://merchant.invalid/billing\n")
	srv.paymentRouter = OpenPaymentRouter(stripeConfig, srv.billingSvc)
	if !srv.paymentRouter.StripeCheckoutEnabled() {
		t.Fatal("fixture did not enable native Checkout")
	}
	postRelay := func(payload []byte, nativeHeader bool) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/payments/webhook/stripe", bytes.NewReader(payload))
		request.Header.Set("X-Sakura-Signature", stripeProv.ComputeSignature(payload))
		if nativeHeader {
			request.Header.Set("Stripe-Signature", "")
		}
		recorder := httptest.NewRecorder()
		srv.ServeHTTP(recorder, request)
		return recorder
	}
	if response := postRelay(payPayload, true); response.Code != http.StatusUnauthorized {
		t.Fatalf("invalid native signature fell back to the relay: HTTP %d", response.Code)
	}
	if response := postRelay(payPayload, false); response.Code != http.StatusOK {
		t.Fatalf("pending relay checkout failed after native activation: HTTP %d", response.Code)
	}
	var replay struct{ Data billing.PaymentProcessResult }
	if response := postRelay(payPayload, false); response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &replay) != nil || !replay.Data.AlreadyProcessed {
		t.Fatal("relay callback replay did not report the original settlement")
	}
	owner := tenant.WithContext(t.Context(), tenant.DefaultSelfHostedContext("fixture", "zh-CN"))
	for _, externalID := range []string{"cs_test_native_fixture", "auto_native_fixture"} {
		if _, err := srv.paymentRouter.RecordOrder(owner, billing.PaymentProviderStripe, externalID, 5_000_000); err != nil {
			t.Fatal(err)
		}
		payload := []byte(fmt.Sprintf(`{"external_order_id":%q,"external_event_id":%q,"amount_micros":5000000,"currency":"USD"}`, externalID, "relay_"+externalID))
		if response := postRelay(payload, false); response.Code != http.StatusUnauthorized {
			t.Fatalf("relay signature was accepted for a native order: HTTP %d", response.Code)
		}
	}

	// 4. 查询账务总览 & 开启 AI 开关。
	ovReq := httptest.NewRequest(http.MethodGet, "/api/v1/billing/overview", nil)
	for _, c := range cookies {
		ovReq.AddCookie(c)
	}
	ovRec := httptest.NewRecorder()
	srv.ServeHTTP(ovRec, ovReq)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/billing/overview 期望 200，got=%d body=%s", ovRec.Code, ovRec.Body.String())
	}
	var ovResp struct {
		Data struct {
			Account billing.Account `json:"account"`
		} `json:"data"`
	}
	_ = json.Unmarshal(ovRec.Body.Bytes(), &ovResp)
	if ovResp.Data.Account.AvailableBalanceMicros != 5_000_000 || ovResp.Data.Account.AIEnabled {
		t.Fatalf("账务初始状态不符（余额应为 5,000,000 且 AI 默认关闭）: %+v", ovResp.Data.Account)
	}

	// 5. SaaS 模式下 BYOK 提交内网地址必须被 SSRF 拦截（403），提交公网 HTTPS 成功且列表仅返回脱敏 hint。
	ssrfReq := httptest.NewRequest(http.MethodPost, "/api/v1/byok/credentials", bytes.NewBufferString(`{"name":"bad-local","provider":"ollama","base_url":"https://127.0.0.1:11434/v1","api_key":"sk-local-123456"}`))
	ssrfReq.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		ssrfReq.AddCookie(c)
	}
	ssrfRec := httptest.NewRecorder()
	srv.ServeHTTP(ssrfRec, ssrfReq)
	if ssrfRec.Code != http.StatusForbidden {
		t.Fatalf("SaaS 模式 BYOK 指向 127.0.0.1 必须返回 403，got=%d body=%s", ssrfRec.Code, ssrfRec.Body.String())
	}

	goodBYOKReq := httptest.NewRequest(http.MethodPost, "/api/v1/byok/credentials", bytes.NewBufferString(`{"name":"openai-main","provider":"openai","base_url":"https://api.openai.com/v1","api_key":"sk-live-secret-9988"}`))
	goodBYOKReq.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		goodBYOKReq.AddCookie(c)
	}
	goodBYOKRec := httptest.NewRecorder()
	srv.ServeHTTP(goodBYOKRec, goodBYOKReq)
	if goodBYOKRec.Code != http.StatusCreated {
		t.Fatalf("合法公网 HTTPS BYOK 期望 201，got=%d body=%s", goodBYOKRec.Code, goodBYOKRec.Body.String())
	}
	if bytes.Contains(goodBYOKRec.Body.Bytes(), []byte("sk-live-secret-9988")) {
		t.Fatalf("BYOK 响应严禁包含明文 API Key!")
	}
}
