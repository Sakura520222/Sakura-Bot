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
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// AdmitRequest 描述发起一次 AI 推理前的准入与在途软预占请求。
type AdmitRequest struct {
	IdempotencyKey   string
	BillingMode      string // platform | byok
	Model            string
	MinReserveMicros int64
}

// AdmitResult 返回准入与在途敞口登记结果。
type AdmitResult struct {
	ExposureID     string
	ReservedMicros int64
	BillingMode    string
}

// SettleRequest 描述 AI 调用结束（成功、断流或取消）后的真实/估算用量结算请求。
type SettleRequest struct {
	IdempotencyKey string
	CommunityID    string
	ManagedChatID  string
	ActorUserID    string
	FeatureCode    string
	BillingMode    string // platform | byok
	Provider       string
	Model          string
	Price          ModelPrice
	Usage          llm.Usage
}

// SettleResult 返回幂等结算结果及账户提醒信号。
type SettleResult struct {
	RecordPublicID       string `json:"record_id"`
	TotalCostMicros      int64  `json:"total_cost_micros"`
	BalanceAfterMicros   int64  `json:"balance_after_micros"`
	AlreadySettled       bool   `json:"already_settled"`
	LowBalanceAlert      bool   `json:"low_balance_alert"`
	AutoTopUpRecommended bool   `json:"auto_topup_recommended"`
}

// AccountSettingsPatch 描述允许租户所有者修改的账务偏好配置。
type AccountSettingsPatch struct {
	AIEnabled                *bool  `json:"ai_enabled"`
	AutoTopUpEnabled         *bool  `json:"auto_topup_enabled"`
	AutoTopUpThresholdMicros *int64 `json:"auto_topup_threshold_micros"`
	AutoTopUpAmountMicros    *int64 `json:"auto_topup_amount_micros"`
	LowBalanceAlertMicros    *int64 `json:"low_balance_alert_micros"`
}

// Service 提供行级锁账户管理、信用分层在途敞口保护、幂等账本结算与套餐权益查询。
type Service struct {
	scoped   *database.ScopedDB
	platform *database.PlatformDB
	dialect  database.Dialect
	nowFn    func() time.Time

	// sqliteMu 仅在 SQLite 测试方言下串行化同进程写事务（MySQL 生产走 InnoDB 账户行级 FOR UPDATE 零全局锁）。
	sqliteMu sync.Mutex
}

// NewService 构造商业化计费与权益服务。
func NewService(platform *database.PlatformDB, dialect database.Dialect) *Service {
	if dialect == "" {
		dialect = database.DialectMySQL
	}
	return &Service{
		scoped:   platform.Scoped(),
		platform: platform,
		dialect:  dialect,
		nowFn:    func() time.Time { return time.Now().UTC() },
	}
}

func (s *Service) lockIfSQLite() func() {
	if s.dialect != database.DialectSQLite {
		return func() {}
	}
	s.sqliteMu.Lock()
	return s.sqliteMu.Unlock
}

func (s *Service) forUpdateSuffix() string {
	if s.dialect == database.DialectMySQL {
		return " FOR UPDATE"
	}
	return ""
}

// EnsureAccount 幂等初始化当前租户的账务账户（AI 默认关闭，符合 RFC §8.1）。
func (s *Service) EnsureAccount(ctx context.Context) (*Account, error) {
	tenantID, err := s.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	unlock := s.lockIfSQLite()
	defer unlock()

	if err := s.ensureAccount(ctx, s.scoped, tenantID); err != nil {
		return nil, err
	}
	return s.GetAccount(ctx)
}

func (s *Service) ensureAccount(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, tenantID string) error {
	nowStr := s.nowFn().Format("2006-01-02 15:04:05.000000")
	var err error
	if s.dialect == database.DialectSQLite {
		_, err = q.ExecContext(ctx, `
			INSERT OR IGNORE INTO billing_accounts
				(tenant_id, available_balance_micros, reserved_exposure_micros, credit_limit_micros, credit_tier, max_inflight_platform, ai_enabled, auto_topup_enabled, auto_topup_threshold_micros, auto_topup_amount_micros, low_balance_alert_micros, updated_at)
			VALUES (?, 0, 0, 0, 'prepaid', 4, FALSE, FALSE, 0, 0, 1000000, ?)
		`, tenantID, nowStr)
	} else {
		_, err = q.ExecContext(ctx, `
			INSERT IGNORE INTO billing_accounts
				(tenant_id, available_balance_micros, reserved_exposure_micros, credit_limit_micros, credit_tier, max_inflight_platform, ai_enabled, auto_topup_enabled, auto_topup_threshold_micros, auto_topup_amount_micros, low_balance_alert_micros, updated_at)
			VALUES (?, 0, 0, 0, 'prepaid', 4, FALSE, FALSE, 0, 0, 1000000, ?)
		`, tenantID, nowStr)
	}
	if err != nil {
		return fmt.Errorf("初始化账务账户失败: %w", err)
	}
	return nil
}

// GetAccount 读取当前租户账务账户状态。
func (s *Service) GetAccount(ctx context.Context) (*Account, error) {
	tenantID, err := s.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.scoped.QueryRowContext(ctx, `
		SELECT tenant_id, available_balance_micros, reserved_exposure_micros, credit_limit_micros,
		       credit_tier, max_inflight_platform, ai_enabled, auto_topup_enabled,
		       auto_topup_threshold_micros, auto_topup_amount_micros, low_balance_alert_micros
		FROM billing_accounts
		WHERE tenant_id = ?
	`, tenantID)
	if err != nil {
		return nil, err
	}
	var a Account
	if err := row.Scan(
		&a.TenantID, &a.AvailableBalanceMicros, &a.ReservedExposureMicros, &a.CreditLimitMicros,
		&a.CreditTier, &a.MaxInflightPlatform, &a.AIEnabled, &a.AutoTopUpEnabled,
		&a.AutoTopUpThresholdMicros, &a.AutoTopUpAmountMicros, &a.LowBalanceAlertMicros,
	); err != nil {
		return nil, err
	}
	return &a, nil
}

// UpdateAccountSettings 更新租户 AI 总开关、低余额提醒与自动充值阈值。
// 只改写请求中显式给出的列：整行「读-改-写」会让两个并发请求互相覆盖对方刚保存的字段
// （例如一个页签刚开启 AI，另一个页签保存提醒阈值时又把 AI 写回关闭）。
func (s *Service) UpdateAccountSettings(ctx context.Context, patch AccountSettingsPatch) (*Account, error) {
	if _, err := s.EnsureAccount(ctx); err != nil {
		return nil, err
	}
	tenantID, err := s.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}

	// 未提供或为负值的字段传入 NULL，经 COALESCE 保留库中现值。
	var aiEnabled, autoTopUp any
	var autoThreshold, autoAmount, alertThreshold any
	if patch.AIEnabled != nil {
		aiEnabled = *patch.AIEnabled
	}
	if patch.AutoTopUpEnabled != nil {
		autoTopUp = *patch.AutoTopUpEnabled
	}
	if patch.AutoTopUpThresholdMicros != nil && *patch.AutoTopUpThresholdMicros >= 0 {
		autoThreshold = *patch.AutoTopUpThresholdMicros
	}
	if patch.AutoTopUpAmountMicros != nil && *patch.AutoTopUpAmountMicros >= 0 {
		autoAmount = *patch.AutoTopUpAmountMicros
	}
	if patch.LowBalanceAlertMicros != nil && *patch.LowBalanceAlertMicros >= 0 {
		alertThreshold = *patch.LowBalanceAlertMicros
	}

	unlock := s.lockIfSQLite()
	defer unlock()

	nowStr := s.nowFn().Format("2006-01-02 15:04:05.000000")
	if _, err := s.scoped.ExecContext(ctx, `
		UPDATE billing_accounts
		SET ai_enabled = COALESCE(?, ai_enabled),
		    auto_topup_enabled = COALESCE(?, auto_topup_enabled),
		    auto_topup_threshold_micros = COALESCE(?, auto_topup_threshold_micros),
		    auto_topup_amount_micros = COALESCE(?, auto_topup_amount_micros),
		    low_balance_alert_micros = COALESCE(?, low_balance_alert_micros),
		    updated_at = ?
		WHERE tenant_id = ?
	`, aiEnabled, autoTopUp, autoThreshold, autoAmount, alertThreshold, nowStr, tenantID); err != nil {
		return nil, fmt.Errorf("更新账务设置失败: %w", err)
	}
	return s.GetAccount(ctx)
}

// SetCreditTier 由平台控制面调整租户信用层级、后付授信额度与最大在途槽位数。
func (s *Service) SetCreditTier(ctx context.Context, tier string, creditLimitMicros int64, maxInflight int) error {
	acc, err := s.EnsureAccount(ctx)
	if err != nil {
		return err
	}
	if creditLimitMicros < 0 {
		creditLimitMicros = 0
	}
	if maxInflight < 1 {
		maxInflight = 1
	}
	unlock := s.lockIfSQLite()
	defer unlock()
	nowStr := s.nowFn().Format("2006-01-02 15:04:05.000000")
	_, err = s.scoped.ExecContext(ctx, `
		UPDATE billing_accounts
		SET credit_tier = ?, credit_limit_micros = ?, max_inflight_platform = ?, updated_at = ?
		WHERE tenant_id = ?
	`, tier, creditLimitMicros, maxInflight, nowStr, acc.TenantID)
	return err
}

// AdmitAndReserve 执行信用分层准入与在途并发敞口保护（RFC §8.4）：
//   - BYOK 模式：平台零收费、零预占、无单次截断，只需 AI 已开启即可直接放行；
//   - Platform API 模式：在账户行级锁内检查余额 + 授信 - 在途预占，并登记一笔轻量最小软预占；
//     低余额预付账号严格受在途槽位数与最小软预占保护，100% 阻断 `$0.01` 并发 200 请求刷穿攻击，
//     同时绝不对单次正常长上下文/长输出请求施加人为 max_tokens 硬截断！
func (s *Service) AdmitAndReserve(ctx context.Context, req AdmitRequest) (*AdmitResult, error) {
	return s.admit(ctx, req, nil)
}

// admit can claim an idempotency key exclusively before dispatching an upstream request.
// The durable marker also protects BYOK requests, without consuming a platform slot.
func (s *Service) admit(ctx context.Context, req AdmitRequest, call *SettleRequest) (*AdmitResult, error) {
	tenantID, err := s.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.EnsureAccount(ctx); err != nil {
		return nil, err
	}
	mode := strings.ToLower(strings.TrimSpace(req.BillingMode))
	if mode == "" {
		mode = BillingModePlatform
	}
	if mode == BillingModeUnpriced && (call == nil || call.FeatureCode != SmartForward || call.Provider != "platform" || call.Price.PriceVersion != "") {
		return nil, ErrInferenceInput
	}
	idem := strings.TrimSpace(req.IdempotencyKey)
	if idem == "" {
		idem = database.NewUUIDv7Hex()
	}

	unlock := s.lockIfSQLite()
	defer unlock()

	tx, err := s.scoped.BeginTenantTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	row, err := tx.QueryRowContext(ctx, `
		SELECT available_balance_micros, reserved_exposure_micros, credit_limit_micros,
		       credit_tier, max_inflight_platform, ai_enabled
		FROM billing_accounts
		WHERE tenant_id = ?`+s.forUpdateSuffix(),
		tenantID,
	)
	if err != nil {
		return nil, err
	}
	var acc Account
	acc.TenantID = tenantID
	if err := row.Scan(
		&acc.AvailableBalanceMicros, &acc.ReservedExposureMicros, &acc.CreditLimitMicros,
		&acc.CreditTier, &acc.MaxInflightPlatform, &acc.AIEnabled,
	); err != nil {
		return nil, err
	}
	// Explicitly enabled forwarding without a platform charge has its own
	// owner grant. Other paid AI still uses the account-wide opt-in.
	ruleOptIn := call != nil && call.FeatureCode == SmartForward && (mode == BillingModeUnpriced || mode == BillingModeBYOK)
	if !acc.AIEnabled && !ruleOptIn {
		return nil, ErrAIDisabled
	}

	now := s.nowFn()
	nowStr := now.Format("2006-01-02 15:04:05.000000")

	// 自愈回收：进程崩溃或重启会遗留再也不会结算的在途预占。它们 10 分钟后不再计入并发槽位，
	// 却仍占着 reserved_exposure_micros，最终把账户永久压到「余额不足」。此处已持有账户行锁，
	// 与结算/释放天然串行：先把过期 open 敞口收敛为 expired，再按仍有效的敞口刷新在途总额。
	if expired, err := s.reconcileExpiredExposures(ctx, tx, tenantID, nowStr); err != nil {
		return nil, err
	} else if expired > 0 {
		refRow, err := tx.QueryRowContext(ctx,
			`SELECT reserved_exposure_micros FROM billing_accounts WHERE tenant_id = ?`, tenantID)
		if err != nil {
			return nil, err
		}
		if err := refRow.Scan(&acc.ReservedExposureMicros); err != nil {
			return nil, err
		}
	}

	// BYOK 模式：平台零收费、不扣 Credits、不占用平台敞口槽位。
	if mode == BillingModeBYOK && call == nil {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &AdmitResult{BillingMode: BillingModeBYOK}, nil
	}

	var existingID string
	var existingRes int64
	var status string
	expRow, err := tx.QueryRowContext(ctx, `
		SELECT id, reserved_micros, status FROM billing_exposures
		WHERE tenant_id = ? AND idempotency_key = ?
	`, tenantID, idem)
	if err != nil {
		return nil, err
	}
	if scanErr := expRow.Scan(&existingID, &existingRes, &status); scanErr == nil {
		if call != nil || status != "open" {
			return nil, ErrCallAlreadyClaimed
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &AdmitResult{ExposureID: existingID, ReservedMicros: existingRes, BillingMode: BillingModePlatform}, nil
	} else if !errors.Is(scanErr, sql.ErrNoRows) {
		return nil, scanErr
	}

	minReserve := req.MinReserveMicros
	if minReserve <= 0 {
		minReserve = DefaultMinReserveMicros
	}

	if mode == BillingModeBYOK || mode == BillingModeUnpriced {
		minReserve = 0
	} else if err := s.checkPlatformCapacity(ctx, tx, acc, minReserve); err != nil {
		return nil, err
	}

	expID := database.NewUUIDv7Hex()
	expUntilStr := now.Add(DefaultExposureTTL).Format("2006-01-02 15:04:05.000000")
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO billing_exposures
			(id, tenant_id, idempotency_key, model, reserved_micros, status, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'open', ?, ?, ?)
	`, expID, tenantID, idem, strings.TrimSpace(req.Model), minReserve, expUntilStr, nowStr, nowStr); err != nil {
		return nil, fmt.Errorf("登记在途软预占失败: %w", err)
	}
	if call != nil {
		if err := recordAdmittedCall(ctx, tx, expID, *call, nowStr, expUntilStr); err != nil {
			return nil, err
		}
	}
	if minReserve > 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE billing_accounts
			SET reserved_exposure_micros = reserved_exposure_micros + ?, updated_at = ?
			WHERE tenant_id = ?
		`, minReserve, nowStr, tenantID); err != nil {
			return nil, fmt.Errorf("累加账户在途敞口失败: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &AdmitResult{ExposureID: expID, ReservedMicros: minReserve, BillingMode: mode}, nil
}

func (s *Service) checkPlatformCapacity(ctx context.Context, tx *database.TenantTx, acc Account, minReserve int64) error {
	if acc.SpendableMicros() < minReserve {
		return ErrInsufficientBalance
	}
	var openCount int
	cntRow, err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM billing_exposures
		WHERE tenant_id = ? AND status = 'open' AND reserved_micros > 0
	`, acc.TenantID)
	if err != nil {
		return err
	}
	if err := cntRow.Scan(&openCount); err != nil {
		return err
	}

	// 预付费低信用账号（credit_limit_micros == 0）：按总余额与配置上限双维度约束总并发槽位。
	maxSlots := acc.MaxInflightPlatform
	if maxSlots < 1 {
		maxSlots = 1
	}
	if acc.CreditLimitMicros == 0 {
		totalAffordableSlots := int((acc.AvailableBalanceMicros + acc.CreditLimitMicros) / minReserve)
		if totalAffordableSlots < 1 {
			return ErrInsufficientBalance
		}
		if totalAffordableSlots < maxSlots {
			maxSlots = totalAffordableSlots
		}
	}
	if openCount >= maxSlots {
		return ErrInflightLimitExceeded
	}
	return nil
}

// SettleUsage 幂等落账真实用量（或断流/取消时的 estimated_fallback 用量），释放对应软预占并写入追加式账本。
func (s *Service) SettleUsage(ctx context.Context, req SettleRequest) (*SettleResult, error) {
	tenantID, err := s.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.EnsureAccount(ctx); err != nil {
		return nil, err
	}
	idem := strings.TrimSpace(req.IdempotencyKey)
	if idem == "" {
		return nil, errors.New("结算必须提供非空 idempotency_key")
	}
	mode := strings.ToLower(strings.TrimSpace(req.BillingMode))
	if mode == "" {
		mode = BillingModePlatform
	}
	source := req.Usage.Source
	if source == "" {
		source = llm.UsageSourceProvider
	}

	unlock := s.lockIfSQLite()
	defer unlock()

	tx, err := s.scoped.BeginTenantTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	// 1. 账户行级锁（防止并发扣费竞态）。
	accRow, err := tx.QueryRowContext(ctx, `
		SELECT available_balance_micros, reserved_exposure_micros, credit_limit_micros,
		       auto_topup_enabled, auto_topup_threshold_micros, low_balance_alert_micros
		FROM billing_accounts
		WHERE tenant_id = ?`+s.forUpdateSuffix(),
		tenantID,
	)
	if err != nil {
		return nil, err
	}
	var balance, reserved, creditLimit, autoThreshold, alertThreshold int64
	var autoTopUp bool
	if err := accRow.Scan(&balance, &reserved, &creditLimit, &autoTopUp, &autoThreshold, &alertThreshold); err != nil {
		return nil, err
	}
	settledAt := s.nowFn().UTC()
	nowStr := settledAt.Format("2006-01-02 15:04:05.000000")

	// 2. 幂等校验：若同一 idempotency_key 已落账，直接原样返回，绝不二次扣费！
	var prevPublicID string
	var prevCost int64
	dupRow, err := tx.QueryRowContext(ctx, `
		SELECT public_id, total_cost_micros FROM ai_usage_records
		WHERE tenant_id = ? AND idempotency_key = ?
	`, tenantID, idem)
	if err != nil {
		return nil, err
	}
	if scanErr := dupRow.Scan(&prevPublicID, &prevCost); scanErr == nil {
		// 幂等重放：同一 idempotency_key 若还挂着未关闭的在途敞口（例如请求结算后又被同键重新
		// AdmitAndReserve），一并释放，否则这笔预占永远不会被结算、持续占用账户可用额度。
		if _, err := s.releaseOpenExposures(ctx, tx, tenantID, idem, nowStr); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &SettleResult{
			RecordPublicID:     prevPublicID,
			TotalCostMicros:    prevCost,
			BalanceAfterMicros: balance,
			AlreadySettled:     true,
		}, nil
	} else if !errors.Is(scanErr, sql.ErrNoRows) {
		return nil, scanErr
	}

	// 3. 若存在对应在途软预占，原子释放之。
	var openExpID string
	var openExpMicros int64
	expRow, err := tx.QueryRowContext(ctx, `
		SELECT id, reserved_micros FROM billing_exposures
		WHERE tenant_id = ? AND idempotency_key = ? AND status = 'open'
	`, tenantID, idem)
	if err != nil {
		return nil, err
	}
	if scanErr := expRow.Scan(&openExpID, &openExpMicros); scanErr == nil {
		if _, err := tx.ExecContext(ctx, `
			UPDATE billing_exposures SET status = 'settled', updated_at = ?
			WHERE tenant_id = ? AND id = ?
		`, nowStr, tenantID, openExpID); err != nil {
			return nil, err
		}
		reserved -= openExpMicros
		if reserved < 0 {
			reserved = 0
		}
	} else if !errors.Is(scanErr, sql.ErrNoRows) {
		return nil, scanErr
	}

	// 4. Only platform calls with a published price change the wallet.
	costMicros := int64(0)
	if mode == BillingModePlatform {
		costMicros = CalculateCostMicros(req.Usage, req.Price)
		if costMicros < 0 || balance < math.MinInt64+costMicros {
			return nil, ErrEvidence
		}
	}
	newBalance := balance - costMicros

	// 5. 写入 ai_usage_records 明细。
	recPublicID := database.NewUUIDv7Hex()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ai_usage_records
			(public_id, tenant_id, community_id, managed_chat_id, actor_user_id, feature_code, idempotency_key,
			 billing_mode, provider, model, usage_source,
			 input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, image_tokens, audio_tokens,
			 price_version, total_cost_micros, settlement_status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'settled', ?)
	`,
		recPublicID, tenantID, strings.TrimSpace(req.CommunityID), req.ManagedChatID, strings.TrimSpace(req.ActorUserID),
		strings.TrimSpace(req.FeatureCode), idem,
		mode, strings.TrimSpace(req.Provider), strings.TrimSpace(req.Model), string(source),
		req.Usage.PromptTokens, req.Usage.CompletionTokens, req.Usage.CacheReadTokens, req.Usage.CacheWriteTokens,
		req.Usage.ReasoningTokens, req.Usage.ImageTokens, req.Usage.AudioTokens,
		strings.TrimSpace(req.Price.PriceVersion), costMicros, nowStr,
	); err != nil {
		return nil, fmt.Errorf("写入 AI 用量记录失败: %w", err)
	}

	// 6. 更新账户余额与在途敞口，并写入追加式不可篡改账本（仅在发生真实扣费时写账本分录）。
	if _, err := tx.ExecContext(ctx, `
		UPDATE billing_accounts
		SET available_balance_micros = ?, reserved_exposure_micros = ?, updated_at = ?
		WHERE tenant_id = ?
	`, newBalance, reserved, nowStr, tenantID); err != nil {
		return nil, fmt.Errorf("更新账户余额失败: %w", err)
	}
	if costMicros > 0 {
		ledgerPublicID := database.NewUUIDv7Hex()
		note := fmt.Sprintf("%s %s (%s)", req.FeatureCode, req.Model, source)
		if len(note) > 255 {
			note = note[:255]
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO usage_ledger
				(public_id, tenant_id, entry_type, amount_micros, balance_after_micros, idempotency_key, reference_id, note, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, ledgerPublicID, tenantID, LedgerTypeAIUsage, -costMicros, newBalance, "usage:"+idem, recPublicID, note, nowStr); err != nil {
			return nil, fmt.Errorf("写入用量账本失败: %w", err)
		}
		if alertThreshold > 0 && newBalance <= alertThreshold {
			if err := s.notice(ctx, tx, "low_balance", recPublicID, "low:"+s.nowFn().UTC().Format(time.DateOnly), newBalance); err != nil {
				return nil, err
			}
		}
	}
	if strings.TrimSpace(req.FeatureCode) == SmartForward {
		if rule := forwardUsageRule(idem); rule != "" {
			if err := s.noticeForwardUsage(ctx, tx, strings.TrimSpace(req.CommunityID), rule, settledAt); err != nil {
				return nil, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return &SettleResult{
		RecordPublicID:       recPublicID,
		TotalCostMicros:      costMicros,
		BalanceAfterMicros:   newBalance,
		AlreadySettled:       false,
		LowBalanceAlert:      alertThreshold > 0 && newBalance <= alertThreshold,
		AutoTopUpRecommended: autoTopUp && autoThreshold > 0 && newBalance <= autoThreshold,
	}, nil
}

// ReleaseExposure 在请求尚未发出给上游即失败时显式释放软预占。
func (s *Service) ReleaseExposure(ctx context.Context, idempotencyKey string) error {
	tenantID, err := s.scoped.TenantID(ctx)
	if err != nil {
		return err
	}
	unlock := s.lockIfSQLite()
	defer unlock()

	tx, err := s.scoped.BeginTenantTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	// Use the same account-before-exposure lock order as admission and settlement.
	// Two releasers must never each subtract the same reservation.
	row, err := tx.QueryRowContext(ctx, `SELECT tenant_id FROM billing_accounts WHERE tenant_id = ?`+s.forUpdateSuffix(), tenantID)
	if err != nil {
		return err
	}
	var lockedID string
	if err := row.Scan(&lockedID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	nowStr := s.nowFn().Format("2006-01-02 15:04:05.000000")
	if _, err := s.releaseOpenExposures(ctx, tx, tenantID, strings.TrimSpace(idempotencyKey), nowStr); err != nil {
		return err
	}
	return tx.Commit()
}

// CreditTopUp 执行幂等充值/赠金入账并追加账本流水（重复同 idempotencyKey 返回已有余额且不二次发币）。
func (s *Service) CreditTopUp(ctx context.Context, amountMicros int64, entryType, idempotencyKey, refID, note string) (balanceAfter int64, alreadyApplied bool, err error) {
	tenantID, err := s.scoped.TenantID(ctx)
	if err != nil {
		return 0, false, err
	}
	if amountMicros <= 0 {
		return 0, false, errors.New("入账金额必须大于 0")
	}
	if _, err := s.EnsureAccount(ctx); err != nil {
		return 0, false, err
	}
	idem := strings.TrimSpace(idempotencyKey)
	if idem == "" {
		return 0, false, errors.New("入账必须提供非空 idempotency_key")
	}
	if entryType == "" {
		entryType = LedgerTypeTopUp
	}

	unlock := s.lockIfSQLite()
	defer unlock()

	tx, err := s.scoped.BeginTenantTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback() //nolint:errcheck

	balance, applied, err := s.creditTopUpTx(ctx, tx, tenantID, amountMicros, entryType, idem, refID, note)
	if err != nil {
		return 0, false, err
	}
	return balance, applied, tx.Commit()
}

func (s *Service) creditTopUpTx(ctx context.Context, tx *database.TenantTx, tenantID string, amountMicros int64, entryType, idem, refID, note string) (int64, bool, error) {
	accRow, err := tx.QueryRowContext(ctx, `
		SELECT available_balance_micros FROM billing_accounts
		WHERE tenant_id = ?`+s.forUpdateSuffix(),
		tenantID,
	)
	if err != nil {
		return 0, false, err
	}
	var current int64
	if err := accRow.Scan(&current); err != nil {
		return 0, false, err
	}

	var prevBal int64
	dupRow, err := tx.QueryRowContext(ctx, `
		SELECT balance_after_micros FROM usage_ledger
		WHERE tenant_id = ? AND idempotency_key = ?
	`, tenantID, idem)
	if err != nil {
		return 0, false, err
	}
	if scanErr := dupRow.Scan(&prevBal); scanErr == nil {
		return prevBal, true, nil
	} else if !errors.Is(scanErr, sql.ErrNoRows) {
		return 0, false, scanErr
	}

	if balanceWouldOverflow(current, amountMicros) {
		return 0, false, errors.New("充值后余额超出整数范围")
	}
	newBal := current + amountMicros
	nowStr := s.nowFn().Format("2006-01-02 15:04:05.000000")
	if _, err := tx.ExecContext(ctx, `
		UPDATE billing_accounts SET available_balance_micros = ?, updated_at = ?
		WHERE tenant_id = ?
	`, newBal, nowStr, tenantID); err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO usage_ledger
			(public_id, tenant_id, entry_type, amount_micros, balance_after_micros, idempotency_key, reference_id, note, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, database.NewUUIDv7Hex(), tenantID, entryType, amountMicros, newBal, idem, strings.TrimSpace(refID), strings.TrimSpace(note), nowStr); err != nil {
		return 0, false, err
	}
	return newBal, false, nil
}

// ListUsageRecords 返回当前租户最近 N 条 AI 用量明细（仅暴露 public_id，防自增 ID 遍历）。
func (s *Service) ListUsageRecords(ctx context.Context, limit int) ([]UsageRecord, error) {
	tenantID, err := s.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.scoped.QueryContext(ctx, `
		SELECT public_id, tenant_id, community_id, managed_chat_id, actor_user_id, feature_code, idempotency_key,
		       billing_mode, provider, model, usage_source,
		       input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, image_tokens, audio_tokens,
		       price_version, total_cost_micros, settlement_status, CAST(created_at AS CHAR)
		FROM ai_usage_records
		WHERE tenant_id = ?
		ORDER BY id DESC
		LIMIT ?
	`, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []UsageRecord
	for rows.Next() {
		var r UsageRecord
		var src, createdRaw string
		if err := rows.Scan(
			&r.PublicID, &r.TenantID, &r.CommunityID, &r.ManagedChatID, &r.ActorUserID, &r.FeatureCode, &r.IdempotencyKey,
			&r.BillingMode, &r.Provider, &r.Model, &src,
			&r.InputTokens, &r.OutputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.ReasoningTokens, &r.ImageTokens, &r.AudioTokens,
			&r.PriceVersion, &r.TotalCostMicros, &r.SettlementStatus, &createdRaw,
		); err != nil {
			return nil, err
		}
		r.UsageSource = llm.UsageSource(src)
		if r.FeatureCode == SmartForward {
			r.DistributionRuleID = forwardUsageRule(r.IdempotencyKey)
		}
		if t, ok := parseDBTime(createdRaw); ok {
			r.CreatedAt = t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type ForwardingUsage struct {
	Calls  int64 `json:"calls"`
	Input  int64 `json:"input_tokens"`
	Output int64 `json:"output_tokens"`
	Cost   int64 `json:"cost_micros"`
}

func (s *Service) ForwardingUsage(ctx context.Context, community, rule string) (ForwardingUsage, error) {
	var v ForwardingUsage
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return v, err
	}
	if raw, e := hex.DecodeString(rule); e != nil || len(raw) != 16 || community == "" {
		return v, ErrInferenceInput
	}
	row, err := s.scoped.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(input_tokens),0),COALESCE(SUM(output_tokens),0),COALESCE(SUM(total_cost_micros),0) FROM ai_usage_records
		WHERE tenant_id=? AND community_id=? AND feature_code=? AND idempotency_key LIKE ?`, tid, community, SmartForward, forwardUsageKey+rule+":%")
	if err != nil {
		return v, err
	}
	err = row.Scan(&v.Calls, &v.Input, &v.Output, &v.Cost)
	return v, err
}

// ListLedgerEntries 返回当前租户最近 N 条追加式账本流水（仅暴露 public_id）。
func (s *Service) ListLedgerEntries(ctx context.Context, limit int) ([]LedgerEntry, error) {
	tenantID, err := s.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.scoped.QueryContext(ctx, `
		SELECT public_id, tenant_id, entry_type, amount_micros, balance_after_micros,
		       idempotency_key, reference_id, note, CAST(created_at AS CHAR)
		FROM usage_ledger
		WHERE tenant_id = ?
		ORDER BY id DESC
		LIMIT ?
	`, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []LedgerEntry
	for rows.Next() {
		var e LedgerEntry
		var createdRaw string
		if err := rows.Scan(
			&e.PublicID, &e.TenantID, &e.EntryType, &e.AmountMicros, &e.BalanceAfterMicros,
			&e.IdempotencyKey, &e.ReferenceID, &e.Note, &createdRaw,
		); err != nil {
			return nil, err
		}
		if t, ok := parseDBTime(createdRaw); ok {
			e.CreatedAt = t
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// reconcileExpiredExposures 把已过期的在途软预占收敛为 expired，并把账户在途总额对齐到仍有效的敞口之和，
// 返回被回收的敞口数量。必须在持有 billing_accounts 行锁的事务内调用，从而与结算/释放串行执行。
func (s *Service) reconcileExpiredExposures(ctx context.Context, tx *database.TenantTx, tenantID, nowStr string) (int64, error) {
	res, err := tx.ExecContext(ctx, `
		UPDATE billing_exposures SET status = 'expired', updated_at = ?
		WHERE tenant_id = ? AND status = 'open' AND expires_at <= ?
		  AND NOT EXISTS (SELECT 1 FROM billing_inference_calls c
		    WHERE c.tenant_id=billing_exposures.tenant_id AND c.id=billing_exposures.id AND c.state NOT IN ('settled','voided'))
	`, nowStr, tenantID, nowStr)
	if err != nil {
		return 0, err
	}
	expired, err := res.RowsAffected()
	if err != nil || expired == 0 {
		return 0, err
	}
	return expired, syncReservedExposure(ctx, tx, tenantID, nowStr)
}

// releaseOpenExposures 释放指定幂等键下仍为 open 的在途敞口，返回释放数量，并同步账户在途总额。
func (s *Service) releaseOpenExposures(ctx context.Context, tx *database.TenantTx, tenantID, idempotencyKey, nowStr string) (int64, error) {
	res, err := tx.ExecContext(ctx, `
		UPDATE billing_exposures SET status = 'released', updated_at = ?
		WHERE tenant_id = ? AND idempotency_key = ? AND status = 'open'
	`, nowStr, tenantID, idempotencyKey)
	if err != nil {
		return 0, err
	}
	released, err := res.RowsAffected()
	if err != nil || released == 0 {
		return 0, err
	}
	return released, syncReservedExposure(ctx, tx, tenantID, nowStr)
}

// syncReservedExposure 以仍为 open 的敞口之和为准刷新账户在途总额，修复任何来源造成的漂移。
func syncReservedExposure(ctx context.Context, tx *database.TenantTx, tenantID, nowStr string) error {
	var openSum int64
	row, err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(reserved_micros), 0) FROM billing_exposures
		WHERE tenant_id = ? AND status = 'open'
	`, tenantID)
	if err != nil {
		return err
	}
	if err := row.Scan(&openSum); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE billing_accounts SET reserved_exposure_micros = ?, updated_at = ?
		WHERE tenant_id = ?
	`, openSum, nowStr, tenantID)
	return err
}

func parseDBTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// EnsureTenantContextHelper 仅用于确保包引用 tenant 约束保持清晰。
var _ = tenant.RequireTenantID
