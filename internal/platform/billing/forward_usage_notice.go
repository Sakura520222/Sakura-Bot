// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package billing

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

const forwardUsageKey = "completion:forward:"

type forwardingNoticeChannel struct {
	ID       int64  `json:"id"`
	Username string `json:"username,omitempty"`
	Title    string `json:"title,omitempty"`
}

type ForwardingUsageNotice struct {
	UTCDate   string                  `json:"utc_date"`
	Tokens    int64                   `json:"tokens"`
	Threshold int64                   `json:"threshold"`
	Source    forwardingNoticeChannel `json:"source"`
	Target    forwardingNoticeChannel `json:"target"`
}

func forwardUsageRule(key string) string {
	value, ok := strings.CutPrefix(key, forwardUsageKey)
	if !ok {
		return ""
	}
	rule, _, found := strings.Cut(value, ":")
	raw, err := hex.DecodeString(rule)
	if !found || err != nil || len(raw) != 16 {
		return ""
	}
	return rule
}

// Called under the tenant's account lock, after the usage row is inserted.
// Every settlement mode uses that lock and the same idempotency check.
func (s *Service) noticeForwardUsage(ctx context.Context, tx *database.TenantTx, community, rule string, settledAt time.Time) error {
	var policyJSON string
	var notice ForwardingUsageNotice
	row, err := tx.QueryRowContext(ctx, `SELECT p.policy_json,
 COALESCE(src.telegram_chat_id, ext.telegram_chat_id, 0), COALESCE(src.username, ext.username, ''), COALESCE(src.title, ext.title, ''),
 dst.telegram_chat_id, COALESCE(dst.username, ''), COALESCE(dst.title, '')
 FROM forwarding_rules r
 JOIN forward_smart_policies p ON p.tenant_id=r.tenant_id AND p.rule_id=r.id
 JOIN managed_chats dst ON dst.tenant_id=r.tenant_id AND dst.community_id=r.community_id AND dst.id=r.target_asset
 LEFT JOIN managed_chats src ON src.tenant_id=r.tenant_id AND src.community_id=r.community_id AND src.id=r.source_asset
 LEFT JOIN external_source_chats ext ON ext.tenant_id=r.tenant_id AND ext.community_id=r.community_id AND ext.id=r.external_source
 WHERE r.tenant_id=? AND r.community_id=? AND r.id=? AND r.mode='smart'`, tx.TenantID(), community, rule)
	if err != nil {
		return err
	}
	if err := row.Scan(&policyJSON, &notice.Source.ID, &notice.Source.Username, &notice.Source.Title,
		&notice.Target.ID, &notice.Target.Username, &notice.Target.Title); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	var policy struct {
		DailyTokenAlert int64 `json:"daily_token_alert"`
	}
	if err := json.Unmarshal([]byte(policyJSON), &policy); err != nil {
		return err
	}
	if policy.DailyTokenAlert <= 0 {
		return nil
	}

	day := settledAt.UTC().Truncate(24 * time.Hour)
	notice.UTCDate = day.Format(time.DateOnly)
	notice.Threshold = policy.DailyTokenAlert
	key := "forwarding_usage:" + rule + ":" + notice.UTCDate
	row, err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_notices WHERE tenant_id=? AND dedupe_key=?)`, tx.TenantID(), key)
	if err != nil {
		return err
	}
	var notified bool
	if err := row.Scan(&notified); err != nil || notified {
		return err
	}
	row, err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(input_tokens),0)+COALESCE(SUM(output_tokens),0)
 FROM ai_usage_records WHERE tenant_id=? AND community_id=? AND feature_code=? AND settlement_status='settled'
 AND idempotency_key LIKE ? AND created_at>=? AND created_at<?`,
		tx.TenantID(), community, SmartForward, forwardUsageKey+rule+":%",
		day.Format("2006-01-02 15:04:05.000000"), day.AddDate(0, 0, 1).Format("2006-01-02 15:04:05.000000"))
	if err != nil {
		return err
	}
	if err := row.Scan(&notice.Tokens); err != nil || notice.Tokens < notice.Threshold {
		return err
	}
	payload, err := json.Marshal(notice)
	if err != nil {
		return err
	}
	if err := s.notice(ctx, tx, "forwarding_usage", rule, key, 0); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE billing_notices SET forward_usage_json=? WHERE tenant_id=? AND dedupe_key=? AND forward_usage_json IS NULL`,
		string(payload), tx.TenantID(), key)
	return err
}
