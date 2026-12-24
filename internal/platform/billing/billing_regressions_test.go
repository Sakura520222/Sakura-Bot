// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package billing

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const regressTenant = "0000000000007000800000000000000c"

func regressCtx() context.Context {
	return tenant.WithContext(context.Background(), tenant.Context{TenantID: regressTenant})
}

func TestCalculateCostMicrosDoesNotDoubleChargeMultimodalTokens(t *testing.T) {
	// 输入 $1 / 1M token、输出 $2 / 1M token：每 token 恰好 1 micro，便于直接核对。
	price := ModelPrice{InputMicrosPer1M: 1_000_000, OutputMicrosPer1M: 2_000_000}
	textOnly := llm.Usage{PromptTokens: 1200, CompletionTokens: 0}
	withImageAndAudio := llm.Usage{PromptTokens: 1200, CompletionTokens: 0, ImageTokens: 500, AudioTokens: 200}

	if got := CalculateCostMicros(textOnly, price); got != 1200 {
		t.Fatalf("纯文本输入 1200 token 应计 1200 micros，got=%d", got)
	}
	// 图像/音频 token 已包含在 prompt_tokens 内：计费必须与纯文本请求一致，不能变成 1700 token。
	if got := CalculateCostMicros(withImageAndAudio, price); got != 1200 {
		t.Fatalf("多模态 token 不得在 prompt_tokens 之外重复计费：期望 1200，got=%d", got)
	}
}

func TestCalculateCostMicrosRoundsExactTotal(t *testing.T) {
	tests := []struct {
		name  string
		usage llm.Usage
		price ModelPrice
		want  int64
	}{
		{
			name:  "integer total across input cache and output",
			usage: llm.Usage{PromptTokens: 22, CacheReadTokens: 15, CacheWriteTokens: 6, CompletionTokens: 1},
			price: ModelPrice{
				InputMicrosPer1M: 300_000, CacheReadMicrosPer1M: 30_000,
				CacheWriteMicrosPer1M: 375_000, OutputMicrosPer1M: 1_200_000,
			},
			want: 6,
		},
		{
			name:  "fraction rounds up",
			usage: llm.Usage{PromptTokens: 1},
			price: ModelPrice{InputMicrosPer1M: 1_000_001},
			want:  2,
		},
		{
			name:  "default cache and reasoning rates",
			usage: llm.Usage{PromptTokens: 3, CacheReadTokens: 1, CacheWriteTokens: 2, CompletionTokens: 4, ReasoningTokens: 3},
			price: ModelPrice{InputMicrosPer1M: 4_000_000, OutputMicrosPer1M: 2_000_000},
			want:  25,
		},
		{
			name:  "wide numerator fits after division",
			usage: llm.Usage{PromptTokens: 1_000_000},
			price: ModelPrice{InputMicrosPer1M: math.MaxInt64},
			want:  math.MaxInt64,
		},
		{
			name:  "rounding exceeds int64",
			usage: llm.Usage{PromptTokens: 1_000_000, CompletionTokens: 1},
			price: ModelPrice{InputMicrosPer1M: math.MaxInt64, OutputMicrosPer1M: 1},
			want:  -1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CalculateCostMicros(tt.usage, tt.price); got != tt.want {
				t.Fatalf("cost = %d micros, want %d", got, tt.want)
			}
		})
	}
}

func TestExpiredExposuresAreReconciledInsteadOfLockingAccountForever(t *testing.T) {
	_, svc := openBillingTestDB(t)
	ctx := regressCtx()

	start := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	now := start
	svc.nowFn = func() time.Time { return now }

	enabled := true
	if _, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.CreditTopUp(ctx, 10_000, LedgerTypeTopUp, "seed", "ord-1", "seed"); err != nil {
		t.Fatal(err)
	}

	admit := func(key string) error {
		_, err := svc.AdmitAndReserve(ctx, AdmitRequest{IdempotencyKey: key, Model: "m", MinReserveMicros: 5_000})
		return err
	}
	if err := admit("k1"); err != nil {
		t.Fatalf("首笔准入失败: %v", err)
	}
	if err := admit("k2"); err != nil {
		t.Fatalf("第二笔准入失败: %v", err)
	}
	// 余额 $0.01 只够 2 笔 $0.005 的在途预占，第三笔必须被挡住。
	if err := admit("k3"); !errors.Is(err, ErrInflightLimitExceeded) && !errors.Is(err, ErrInsufficientBalance) {
		t.Fatalf("超出余额可承受的并发在途应被拒绝，got=%v", err)
	}

	// 进程在 k1/k2 结算前崩溃：这两笔预占再也不会被结算。11 分钟后其 TTL 已过。
	now = start.Add(11 * time.Minute)
	if err := admit("k3"); err != nil {
		t.Fatalf("过期的在途预占被回收后账户应恢复可用，实际仍被拒绝: %v", err)
	}

	acc, err := svc.GetAccount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if acc.ReservedExposureMicros != 5_000 || acc.SpendableMicros() != 5_000 {
		t.Fatalf("在途总额应只包含仍然有效的 k3：reserved=%d spendable=%d", acc.ReservedExposureMicros, acc.SpendableMicros())
	}
	var expired, open int
	if err := svc.platform.Raw().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM billing_exposures WHERE tenant_id = ? AND status = 'expired'`, regressTenant,
	).Scan(&expired); err != nil {
		t.Fatal(err)
	}
	if err := svc.platform.Raw().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM billing_exposures WHERE tenant_id = ? AND status = 'open'`, regressTenant,
	).Scan(&open); err != nil {
		t.Fatal(err)
	}
	if expired != 2 || open != 1 {
		t.Fatalf("应回收 2 笔过期敞口且仅保留 1 笔有效敞口：expired=%d open=%d", expired, open)
	}

	// 已被回收的敞口即使事后收到迟到结算，也只是一笔普通扣费，不会把在途总额扣成负数。
	if _, err := svc.SettleUsage(ctx, SettleRequest{IdempotencyKey: "k1", BillingMode: BillingModePlatform, Model: "m"}); err != nil {
		t.Fatalf("迟到结算失败: %v", err)
	}
	acc, err = svc.GetAccount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if acc.ReservedExposureMicros != 5_000 {
		t.Fatalf("迟到结算不得二次扣减在途总额: reserved=%d", acc.ReservedExposureMicros)
	}
}

func TestIdempotentSettleReplayReleasesLeakedExposure(t *testing.T) {
	_, svc := openBillingTestDB(t)
	ctx := regressCtx()

	enabled := true
	if _, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{AIEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.CreditTopUp(ctx, 10_000, LedgerTypeTopUp, "seed", "ord-1", "seed"); err != nil {
		t.Fatal(err)
	}
	const key = "replayed"
	if _, err := svc.AdmitAndReserve(ctx, AdmitRequest{IdempotencyKey: key, Model: "m", MinReserveMicros: 5_000}); err != nil {
		t.Fatal(err)
	}
	if res, err := svc.SettleUsage(ctx, SettleRequest{IdempotencyKey: key, BillingMode: BillingModePlatform, Model: "m"}); err != nil || res.AlreadySettled {
		t.Fatalf("首次结算失败: res=%+v err=%v", res, err)
	}

	// 构造泄漏态：该幂等键已结算，却又挂着一笔未关闭的在途预占
	//（生产库中对应「结算后被同键重新 AdmitAndReserve，随后请求未能发出」）。
	raw := svc.platform.Raw()
	if _, err := raw.ExecContext(ctx,
		`UPDATE billing_exposures SET status = 'open' WHERE tenant_id = ? AND idempotency_key = ?`, regressTenant, key,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx,
		`UPDATE billing_accounts SET reserved_exposure_micros = reserved_exposure_micros + 5000 WHERE tenant_id = ?`, regressTenant,
	); err != nil {
		t.Fatal(err)
	}

	// 同键重放结算：不得二次扣费，但必须顺带释放这笔敞口。
	res, err := svc.SettleUsage(ctx, SettleRequest{IdempotencyKey: key, BillingMode: BillingModePlatform, Model: "m"})
	if err != nil || !res.AlreadySettled {
		t.Fatalf("重放结算应幂等返回已结算: res=%+v err=%v", res, err)
	}
	acc, err := svc.GetAccount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if acc.ReservedExposureMicros != 0 || acc.SpendableMicros() != 10_000 {
		t.Fatalf("幂等重放应释放泄漏的在途预占: reserved=%d spendable=%d", acc.ReservedExposureMicros, acc.SpendableMicros())
	}
	var leaked int
	if err := raw.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM billing_exposures WHERE tenant_id = ? AND idempotency_key = ? AND status = 'open'`, regressTenant, key,
	).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("重放结算后不应残留 open 敞口: %d", leaked)
	}
}

func TestUpdateAccountSettingsOnlyTouchesProvidedFields(t *testing.T) {
	_, svc := openBillingTestDB(t)
	ctx := regressCtx()

	enabled := true
	autoEnabled := true
	threshold := int64(2_000_000)
	if _, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{
		AIEnabled:                &enabled,
		AutoTopUpEnabled:         &autoEnabled,
		AutoTopUpThresholdMicros: &threshold,
		LowBalanceAlertMicros:    &threshold,
	}); err != nil {
		t.Fatal(err)
	}

	// 另一处只提交低余额提醒阈值（例如另一个页签）：不得把 AI 总开关等未提及的字段写回旧值。
	newAlert := int64(500_000)
	negative := int64(-1)
	acc, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{LowBalanceAlertMicros: &newAlert, AutoTopUpAmountMicros: &negative})
	if err != nil {
		t.Fatal(err)
	}
	if !acc.AIEnabled || !acc.AutoTopUpEnabled || acc.AutoTopUpThresholdMicros != threshold {
		t.Fatalf("部分更新不得覆盖未提供的字段: %+v", acc)
	}
	if acc.LowBalanceAlertMicros != newAlert {
		t.Fatalf("提供的字段应被更新: %+v", acc)
	}
	if acc.AutoTopUpAmountMicros != 0 {
		t.Fatalf("负值应被忽略而非写入: %+v", acc)
	}

	// 丢更新的确定性复现：读-改-写的窗口位于「读完账户快照」与「写回」之间，两者之间会调用一次 nowFn。
	// 在此处暂停保存提醒阈值的写入者，期间由另一个写入者（多副本部署中的其他实例，不共享本进程互斥锁）
	// 开启 AI，再放行。整行读改写会把暂停者快照里的「AI 关闭」写回；只更新提供的列则不会。
	disabled := false
	if _, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{AIEnabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	paused := make(chan struct{})
	resume := make(chan struct{})
	fixed := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	calls := 0
	svc.nowFn = func() time.Time {
		calls++
		if calls == 2 {
			close(paused)
			<-resume
		}
		return fixed
	}
	alert := int64(750_000)
	done := make(chan error, 1)
	go func() {
		_, err := svc.UpdateAccountSettings(ctx, AccountSettingsPatch{LowBalanceAlertMicros: &alert})
		done <- err
	}()

	<-paused
	if _, err := svc.platform.Raw().ExecContext(ctx,
		`UPDATE billing_accounts SET ai_enabled = 1 WHERE tenant_id = ?`, regressTenant,
	); err != nil {
		t.Fatal(err)
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatalf("保存提醒阈值失败: %v", err)
	}

	svc.nowFn = func() time.Time { return fixed }
	acc, err = svc.GetAccount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !acc.AIEnabled {
		t.Fatalf("保存提醒阈值覆盖了并发写入者刚开启的 AI 总开关（丢更新）: %+v", acc)
	}
	if acc.LowBalanceAlertMicros != alert {
		t.Fatalf("自身提交的字段仍应生效: %+v", acc)
	}
}

func TestBYOKKeyHintNeverExposesShortKeys(t *testing.T) {
	// 长密钥保留首尾各 4 位，便于用户区分多个凭据。
	if got := maskAPIKeyHint("sk-secret-key-99887766"); got != "sk-s****7766" {
		t.Fatalf("长密钥摘要格式不符: %q", got)
	}
	// 短密钥不得泄露任何字符：旧逻辑对 9~12 位的密钥会直接暴露其中 8 位。
	for _, key := range []string{"", "a", "12345678", "123456789", "abcd-987654", "abcdefghijklmnop"[:15]} {
		if got := maskAPIKeyHint(key); got != "****" {
			t.Fatalf("长度 %d 的密钥不得泄露任何字符: %q -> %q", len(key), key, got)
		}
	}
	if got := maskAPIKeyHint("0123456789abcdef"); got != "0123****cdef" {
		t.Fatalf("达到最小长度的密钥应显示首尾: %q", got)
	}
}

func TestPaymentOrderCannotBeCreditedToAnotherTenant(t *testing.T) {
	_, svc := openBillingTestDB(t)
	router := NewPaymentRouter(svc)

	const tenantB = "0000000000007000800000000000000d"
	paid := PaymentWebhookEvent{
		Provider: PaymentProviderRedeemCode, ExternalOrderID: "CODE-SHARED",
		TenantID: regressTenant, AmountMicros: 7_000, Currency: "USD", CreditsMicros: 7_000,
	}
	if _, err := router.ApplyPaidEvent(context.Background(), paid); err != nil {
		t.Fatalf("首次入账失败: %v", err)
	}
	// 订单幂等键全平台唯一：同一订单号换成另一个租户再次提交时不得再次入账。
	paid.TenantID = tenantB
	if _, err := router.ApplyPaidEvent(context.Background(), paid); err == nil {
		t.Fatalf("同一订单不得给另一租户重复入账")
	}

	accB, err := svc.GetAccount(tenant.WithContext(context.Background(), tenant.Context{TenantID: tenantB}))
	if err != nil {
		t.Fatal(err)
	}
	if accB.AvailableBalanceMicros != 0 {
		t.Fatalf("租户 B 不应因复用他人订单号获得 Credits: %+v", accB)
	}
	accA, err := svc.GetAccount(regressCtx())
	if err != nil {
		t.Fatal(err)
	}
	if accA.AvailableBalanceMicros != 7_000 {
		t.Fatalf("租户 A 应恰好入账一次: %+v", accA)
	}
}
