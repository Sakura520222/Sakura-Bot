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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// Entitlements 定义套餐的基础设施与协作资源配额（绝不限制单次 AI 推理 Token 上限，RFC §8.5）。
type Entitlements struct {
	MaxCommunities     int  `json:"max_communities"`
	MaxManagedChats    int  `json:"max_managed_chats"`
	MaxMembers         int  `json:"max_members"`
	MaxUserBots        int  `json:"max_userbots"`
	CustomBot          bool `json:"custom_bot"`
	EdgeRelay          bool `json:"edge_relay"`
	MaxForwardingRules int  `json:"max_forwarding_rules"`
	MaxWorkflows       int  `json:"max_workflows"`
	MaxWikiSpaces      int  `json:"max_wiki_spaces"`
	CustomDomain       bool `json:"custom_domain"`
	StorageMB          int  `json:"storage_mb"`
	RetentionDays      int  `json:"retention_days"`
}

// Plan 表示一个 SaaS 套餐档位定义。
type Plan struct {
	Code               string       `json:"code"`
	Name               string       `json:"name"`
	MonthlyPriceMicros int64        `json:"monthly_price_micros"`
	MonthlyGrantMicros int64        `json:"monthly_grant_micros"`
	GracePeriodDays    int          `json:"grace_period_days"`
	Entitlements       Entitlements `json:"entitlements"`
	Active             bool         `json:"active"`
}

// Subscription 表示租户当前的订阅状态与宽限期信息。
type Subscription struct {
	TenantID           string     `json:"tenant_id"`
	PlanCode           string     `json:"plan_code"`
	Status             string     `json:"status"` // active | grace_period | downgraded_readonly
	CurrentPeriodStart time.Time  `json:"current_period_start"`
	CurrentPeriodEnd   *time.Time `json:"current_period_end,omitempty"`
	GraceUntil         *time.Time `json:"grace_until,omitempty"`
	Plan               Plan       `json:"plan"`
}

// DefaultPlans 返回内置 4 档套餐（Free / Pro / Team / Enterprise），用作缺省与回退定义。
func DefaultPlans() []Plan {
	return []Plan{
		{
			Code: "free", Name: "Free", MonthlyPriceMicros: 0, MonthlyGrantMicros: 1_000_000, GracePeriodDays: 7, Active: true,
			Entitlements: Entitlements{
				MaxCommunities: 1, MaxManagedChats: 3, MaxMembers: 2, MaxUserBots: 0,
				CustomBot: false, EdgeRelay: false, MaxForwardingRules: 3, MaxWorkflows: 2,
				MaxWikiSpaces: 1, CustomDomain: false, StorageMB: 512, RetentionDays: 30,
			},
		},
		{
			Code: "pro", Name: "Pro", MonthlyPriceMicros: 9_900_000, MonthlyGrantMicros: 5_000_000, GracePeriodDays: 7, Active: true,
			Entitlements: Entitlements{
				MaxCommunities: 5, MaxManagedChats: 20, MaxMembers: 5, MaxUserBots: 1,
				CustomBot: true, EdgeRelay: true, MaxForwardingRules: 30, MaxWorkflows: 20,
				MaxWikiSpaces: 5, CustomDomain: true, StorageMB: 10240, RetentionDays: 180,
			},
		},
		{
			Code: "team", Name: "Team", MonthlyPriceMicros: 29_900_000, MonthlyGrantMicros: 20_000_000, GracePeriodDays: 7, Active: true,
			Entitlements: Entitlements{
				MaxCommunities: 20, MaxManagedChats: 100, MaxMembers: 25, MaxUserBots: 5,
				CustomBot: true, EdgeRelay: true, MaxForwardingRules: 200, MaxWorkflows: 100,
				MaxWikiSpaces: 20, CustomDomain: true, StorageMB: 51200, RetentionDays: 365,
			},
		},
		{
			Code: "enterprise", Name: "Enterprise", MonthlyPriceMicros: 99_000_000, MonthlyGrantMicros: 100_000_000, GracePeriodDays: 14, Active: true,
			Entitlements: Entitlements{
				MaxCommunities: 200, MaxManagedChats: 1000, MaxMembers: 200, MaxUserBots: 50,
				CustomBot: true, EdgeRelay: true, MaxForwardingRules: 2000, MaxWorkflows: 1000,
				MaxWikiSpaces: 200, CustomDomain: true, StorageMB: 512000, RetentionDays: 1095,
			},
		},
	}
}

// ListPlans 返回平台已启用的套餐目录。
func (s *Service) ListPlans(ctx context.Context) ([]Plan, error) {
	if s == nil || s.platform == nil || s.platform.Raw() == nil {
		return DefaultPlans(), nil
	}
	//nolint:tenantsql // plans 为平台全局套餐目录表
	rows, err := s.platform.Raw().QueryContext(ctx, `
		SELECT code, name, monthly_price_micros, monthly_grant_micros, grace_period_days, CAST(entitlements AS CHAR), active
		FROM plans
		WHERE active = TRUE
		ORDER BY monthly_price_micros ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Plan
	for rows.Next() {
		var p Plan
		var entRaw string
		if err := rows.Scan(&p.Code, &p.Name, &p.MonthlyPriceMicros, &p.MonthlyGrantMicros, &p.GracePeriodDays, &entRaw, &p.Active); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(entRaw), &p.Entitlements)
		out = append(out, p)
	}
	if len(out) == 0 {
		return DefaultPlans(), nil
	}
	return out, rows.Err()
}

// GetPlan 按套餐编码读取单个套餐定义。
func (s *Service) GetPlan(ctx context.Context, code string) (*Plan, error) {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		code = "free"
	}
	plans, err := s.ListPlans(ctx)
	if err != nil {
		return nil, err
	}
	for i := range plans {
		if plans[i].Code == code {
			return &plans[i], nil
		}
	}
	return nil, fmt.Errorf("未找到套餐 %q", code)
}

// GetSubscription 读取当前租户订阅状态（自动按时间推进 active -> grace_period -> downgraded_readonly，绝不删数据）。
func (s *Service) GetSubscription(ctx context.Context) (*Subscription, error) {
	tenantID, err := s.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	now := s.nowFn()

	row, err := s.scoped.QueryRowContext(ctx, `
		SELECT tenant_id, plan_code, status, CAST(current_period_start AS CHAR),
		       CAST(current_period_end AS CHAR), CAST(grace_until AS CHAR)
		FROM tenant_subscriptions
		WHERE tenant_id = ?
	`, tenantID)
	if err != nil {
		return nil, err
	}
	var sub Subscription
	var startRaw string
	var endNull, graceNull sql.NullString
	scanErr := row.Scan(&sub.TenantID, &sub.PlanCode, &sub.Status, &startRaw, &endNull, &graceNull)
	if errors.Is(scanErr, sql.ErrNoRows) {
		// 默认归属 free 套餐。
		plan, pErr := s.GetPlan(ctx, "free")
		if pErr != nil {
			def := DefaultPlans()[0]
			plan = &def
		}
		return &Subscription{
			TenantID:           tenantID,
			PlanCode:           plan.Code,
			Status:             SubStatusActive,
			CurrentPeriodStart: now,
			Plan:               *plan,
		}, nil
	}
	if scanErr != nil {
		return nil, scanErr
	}
	if t, ok := parseDBTime(startRaw); ok {
		sub.CurrentPeriodStart = t
	}
	if endNull.Valid && strings.TrimSpace(endNull.String) != "" {
		if t, ok := parseDBTime(endNull.String); ok {
			sub.CurrentPeriodEnd = &t
		}
	}
	if graceNull.Valid && strings.TrimSpace(graceNull.String) != "" {
		if t, ok := parseDBTime(graceNull.String); ok {
			sub.GraceUntil = &t
		}
	}

	// 自动演进宽限期与只读降级状态（RFC §8.5：7 天宽限期内不中断核心群管，超期后仅只读保留不删库）。
	plan, err := s.GetPlan(ctx, sub.PlanCode)
	if err != nil {
		def := DefaultPlans()[0]
		plan = &def
	}
	sub.Plan = *plan

	sub.applyExpiry(now)
	return &sub, nil
}

func (sub *Subscription) applyExpiry(now time.Time) {
	if sub.PlanCode != "free" && sub.CurrentPeriodEnd != nil && now.After(*sub.CurrentPeriodEnd) {
		graceDays := sub.Plan.GracePeriodDays
		if graceDays <= 0 {
			graceDays = 7
		}
		graceEnd := sub.CurrentPeriodEnd.Add(time.Duration(graceDays) * 24 * time.Hour)
		if sub.GraceUntil != nil {
			graceEnd = *sub.GraceUntil
		} else {
			sub.GraceUntil = &graceEnd
		}
		if now.Before(graceEnd) {
			sub.Status = SubStatusGracePeriod
		} else {
			sub.Status = SubStatusDowngradedReadOnly
		}
	}
}

// UpsertSubscription 为当前租户设置或续费订阅套餐（自动计算 7 天宽限期终点）。
func (s *Service) UpsertSubscription(ctx context.Context, planCode string, periodStart time.Time, periodEnd *time.Time) (*Subscription, error) {
	tenantID, err := s.scoped.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	plan, err := s.GetPlan(ctx, planCode)
	if err != nil {
		return nil, err
	}
	if periodStart.IsZero() {
		periodStart = s.nowFn()
	}

	var endArg, graceArg any
	if periodEnd != nil {
		e := periodEnd.UTC()
		endArg = e.Format("2006-01-02 15:04:05.000000")
		graceDays := plan.GracePeriodDays
		if graceDays <= 0 {
			graceDays = 7
		}
		g := e.Add(time.Duration(graceDays) * 24 * time.Hour)
		graceArg = g.Format("2006-01-02 15:04:05.000000")
	}

	unlock := s.lockIfSQLite()
	defer unlock()

	nowStr := s.nowFn().Format("2006-01-02 15:04:05.000000")
	startStr := periodStart.UTC().Format("2006-01-02 15:04:05.000000")
	err = s.writeSubscription(ctx, s.scoped, tenantID, plan.Code, startStr, endArg, graceArg, nowStr)
	if err != nil {
		return nil, fmt.Errorf("更新订阅套餐失败: %w", err)
	}
	return s.GetSubscription(ctx)
}

func (s *Service) writeSubscription(ctx context.Context, writer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, tenantID, code, startStr string, endArg, graceArg any, nowStr string) error {
	var err error
	if s.dialect == database.DialectSQLite {
		_, err = writer.ExecContext(ctx, `
			INSERT INTO tenant_subscriptions
				(tenant_id, plan_code, status, current_period_start, current_period_end, grace_until, updated_at)
			VALUES (?, ?, 'active', ?, ?, ?, ?)
			ON CONFLICT(tenant_id) DO UPDATE SET
				plan_code = excluded.plan_code,
				status = excluded.status,
				current_period_start = excluded.current_period_start,
				current_period_end = excluded.current_period_end,
				grace_until = excluded.grace_until,
				updated_at = excluded.updated_at
		`, tenantID, code, startStr, endArg, graceArg, nowStr)
	} else {
		_, err = writer.ExecContext(ctx, `
			INSERT INTO tenant_subscriptions
				(tenant_id, plan_code, status, current_period_start, current_period_end, grace_until, updated_at)
			VALUES (?, ?, 'active', ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE
				plan_code = VALUES(plan_code),
				status = VALUES(status),
				current_period_start = VALUES(current_period_start),
				current_period_end = VALUES(current_period_end),
				grace_until = VALUES(grace_until),
				updated_at = VALUES(updated_at)
		`, tenantID, code, startStr, endArg, graceArg, nowStr)
	}
	return err
}

// CheckResourceEntitlement 校验租户新增/启用某类托管资源是否满足当前套餐与宽限期策略。
//   - grace_period（7 天宽限期）：放行现有配额内操作（仅提示续费，不中断核心业务）；
//   - downgraded_readonly（宽限期已过）：超出免费版额度的写入操作返回 ErrSubscriptionReadOnly，历史数据只读保留。
func (s *Service) CheckResourceEntitlement(ctx context.Context, metric string, targetCount int) error {
	sub, err := s.GetSubscription(ctx)
	if err != nil {
		return err
	}
	effective := sub.Plan.Entitlements
	if sub.Status == SubStatusDowngradedReadOnly {
		freePlan, fErr := s.GetPlan(ctx, "free")
		if fErr == nil {
			effective = freePlan.Entitlements
		} else {
			effective = DefaultPlans()[0].Entitlements
		}
	}

	limit := 0
	switch metric {
	case "communities":
		limit = effective.MaxCommunities
	case "managed_chats":
		limit = effective.MaxManagedChats
	case "members":
		limit = effective.MaxMembers
	case "userbots":
		limit = effective.MaxUserBots
	case "forwarding_rules":
		limit = effective.MaxForwardingRules
	case "workflows":
		limit = effective.MaxWorkflows
	case "wiki_spaces":
		limit = effective.MaxWikiSpaces
	case "custom_bot":
		if !effective.CustomBot {
			if sub.Status == SubStatusDowngradedReadOnly {
				return ErrSubscriptionReadOnly
			}
			return ErrEntitlementExceeded
		}
		return nil
	case "custom_domain":
		if effective.CustomDomain {
			return nil
		}
		return ErrEntitlementExceeded
	case "edge_relay":
		if !effective.EdgeRelay {
			if sub.Status == SubStatusDowngradedReadOnly {
				return ErrSubscriptionReadOnly
			}
			return ErrEntitlementExceeded
		}
		return nil
	default:
		return nil
	}

	if targetCount > limit {
		if sub.Status == SubStatusDowngradedReadOnly {
			return ErrSubscriptionReadOnly
		}
		return ErrEntitlementExceeded
	}
	return nil
}

// AdmitManagedChat runs in the same transaction as the challenge and asset insert.
// Locking the tenant before the first snapshot read serializes confirmations across replicas.
func (s *Service) AdmitManagedChat(ctx context.Context, tx *database.TenantTx) error {
	return s.admitResource(ctx, tx.QueryRowContext, "managed_chats")
}

func (s *Service) AdmitForwardingRule(ctx context.Context, tx *database.TenantTx) error {
	return s.admitResource(ctx, tx.QueryRowContext, "forwarding_rules")
}

// AdmitInPlaceForwardingRule preserves the original deployment owner's own
// forwarding configuration. Ordinary tenants continue through plan admission.
func (s *Service) AdmitInPlaceForwardingRule(ctx context.Context, tx *database.TenantTx) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	if tc.TenantID == tenant.DefaultTenantID && tc.ActorID != "" && tc.HasRole(tenant.RolePlatformOwner) {
		return s.lockActiveTenant(ctx, tx.QueryRowContext, tc.TenantID)
	}
	return s.AdmitForwardingRule(ctx, tx)
}

func (s *Service) AdmitWikiSpace(ctx context.Context, tx *database.TenantTx) error {
	return s.admitResource(ctx, tx.QueryRowContext, "wiki_spaces")
}

func (s *Service) AdmitWikiDomain(ctx context.Context, tx *database.TenantTx) error {
	return s.admitResource(ctx, tx.QueryRowContext, "custom_domain")
}

func (s *Service) AdmitWorkflow(ctx context.Context, tx *database.TenantTx) error {
	return s.admitResource(ctx, tx.QueryRowContext, "workflows")
}

// AdmitTeamResource runs on the transaction which creates a community or activates a member.
func (s *Service) AdmitTeamResource(ctx context.Context, tx *sql.Tx, metric string) error {
	return s.admitResource(ctx, func(ctx context.Context, q string, args ...any) (*sql.Row, error) {
		return tx.QueryRowContext(ctx, q, args...), nil
	}, metric)
}

func (s *Service) AdmitStorage(ctx context.Context, tx *sql.Tx, size int64) error {
	if size <= 0 {
		return ErrEntitlementExceeded
	}
	return s.admitResource(ctx, func(ctx context.Context, q string, args ...any) (*sql.Row, error) {
		return tx.QueryRowContext(ctx, q, args...), nil
	}, "storage", size)
}

func (s *Service) admitResource(ctx context.Context, queryRow func(context.Context, string, ...any) (*sql.Row, error), metric string, requested ...int64) error {
	if s == nil {
		return errors.New("套餐服务尚未就绪")
	}
	tid, err := s.scoped.TenantID(ctx)
	if err != nil {
		return err
	}
	if err := s.lockActiveTenant(ctx, queryRow, tid); err != nil {
		return err
	}
	row, err := queryRow(ctx, `SELECT COALESCE(s.plan_code,'free'), COALESCE(s.status,'active'), CAST(s.current_period_end AS CHAR),
		CAST(s.grace_until AS CHAR), COALESCE(p.grace_period_days,f.grace_period_days), CAST(COALESCE(p.entitlements,f.entitlements) AS CHAR),
		CAST(f.entitlements AS CHAR) FROM tenants t LEFT JOIN tenant_subscriptions s ON s.tenant_id=t.id
		JOIN plans f ON f.code='free' LEFT JOIN plans p ON p.code=s.plan_code AND p.active=TRUE WHERE t.id=?`, tid)
	if err != nil {
		return err
	}
	var sub Subscription
	var end, grace sql.NullString
	var entRaw, freeRaw string
	if err := row.Scan(&sub.PlanCode, &sub.Status, &end, &grace, &sub.Plan.GracePeriodDays, &entRaw, &freeRaw); err != nil {
		return err
	}
	if end.Valid {
		date, ok := parseDBTime(end.String)
		if !ok {
			return errors.New("订阅到期时间无效")
		}
		sub.CurrentPeriodEnd = &date
	}
	if grace.Valid {
		date, ok := parseDBTime(grace.String)
		if !ok {
			return errors.New("订阅宽限期无效")
		}
		sub.GraceUntil = &date
	}
	sub.applyExpiry(s.nowFn())
	if sub.Status == SubStatusDowngradedReadOnly {
		entRaw = freeRaw
	}
	var ent Entitlements
	if err := json.Unmarshal([]byte(entRaw), &ent); err != nil {
		return err
	}
	if metric == "custom_bot" {
		if ent.CustomBot {
			return nil
		}
		if sub.Status == SubStatusDowngradedReadOnly {
			return ErrSubscriptionReadOnly
		}
		return ErrEntitlementExceeded
	}
	if metric == "custom_domain" {
		if ent.CustomDomain {
			return nil
		}
		return ErrEntitlementExceeded
	}
	if metric == "storage" {
		if len(requested) != 1 {
			return ErrEntitlementExceeded
		}
		row, err = queryRow(ctx, `SELECT COALESCE(SUM(size_bytes),0) FROM media_objects WHERE tenant_id=? AND module='community-media'`, tid)
		if err != nil {
			return err
		}
		var used int64
		if err := row.Scan(&used); err != nil {
			return err
		}
		if requested[0] > int64(ent.StorageMB)*(1<<20)-used {
			if sub.Status == SubStatusDowngradedReadOnly {
				return ErrSubscriptionReadOnly
			}
			return ErrEntitlementExceeded
		}
		return nil
	}
	var countSQL string
	var limit int
	switch metric {
	case "workflows":
		countSQL, limit = `SELECT COUNT(*) FROM workflows WHERE tenant_id=? AND archived=FALSE`, ent.MaxWorkflows
	case "wiki_spaces":
		countSQL, limit = `SELECT COUNT(*) FROM wiki_spaces WHERE tenant_id=? AND deleted=FALSE`, ent.MaxWikiSpaces
	case "userbots":
		countSQL, limit = `SELECT COUNT(*) FROM tenant_userbots WHERE tenant_id=? AND state IN ('authorizing','ready','revoking')`, ent.MaxUserBots
	case "managed_chats":
		countSQL, limit = `SELECT COUNT(*) FROM managed_chats WHERE tenant_id=?`, ent.MaxManagedChats
	case "forwarding_rules":
		countSQL, limit = `SELECT COUNT(*) FROM forwarding_rules WHERE tenant_id=? AND replaced_by=''`, ent.MaxForwardingRules
	case "communities":
		countSQL, limit = `SELECT COUNT(*) FROM communities WHERE tenant_id=?`, ent.MaxCommunities
	case "members":
		countSQL, limit = `SELECT COUNT(*) FROM tenant_members WHERE tenant_id=? AND status='active'`, ent.MaxMembers
	default:
		return errors.New("未知的套餐资源类型")
	}
	row, err = queryRow(ctx, countSQL, tid)
	if err != nil {
		return err
	}
	var current int
	if err := row.Scan(&current); err != nil {
		return err
	}
	if current >= limit {
		if sub.Status == SubStatusDowngradedReadOnly {
			return ErrSubscriptionReadOnly
		}
		return ErrEntitlementExceeded
	}
	return nil
}

func (s *Service) lockActiveTenant(ctx context.Context, queryRow func(context.Context, string, ...any) (*sql.Row, error), tid string) error {
	row, err := queryRow(ctx, `SELECT id AS tenant_id FROM tenants WHERE id = ? AND status = 'active'`+s.forUpdateSuffix(), tid)
	if err != nil {
		return err
	}
	var lockedID string
	return row.Scan(&lockedID)
}
