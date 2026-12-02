// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"golang.org/x/sync/errgroup"
)

func (m *CustomAccounts) allowed(ctx context.Context, tid string) error {
	if m.billing == nil {
		return ErrCustomUnavailable
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	return m.billing.CheckResourceEntitlement(ctx, "custom_bot", 1)
}

func planEnded(err error) bool {
	return errors.Is(err, billing.ErrEntitlementExceeded) || errors.Is(err, billing.ErrSubscriptionReadOnly)
}

// reconcile serializes Telegram registration changes with configuration changes for one
// account. A retry uses the same generated secret and URL while the generation is current.
func (m *CustomAccounts) reconcile(ctx context.Context, id string) error {
	tx, err := m.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now()
	record, err := readCustom(tx.QueryRowContext(ctx, "SELECT "+customColumns+" FROM tenant_custom_bots c WHERE c.id=? AND "+customReconcileDue+m.lockSuffix(), id, now.UnixMilli()))
	if errors.Is(err, ErrCustomInactive) {
		return nil
	}
	if err != nil {
		return err
	}
	var tenantStatus string
	// The account lock serializes registration with credential removal. Read
	// the committed tenant state before starting the Telegram operation.
	err = tx.QueryRowContext(ctx, `SELECT status FROM tenants WHERE id=?`, record.tenantID).Scan(&tenantStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if tenantStatus != "active" {
		return nil
	}
	v, workErr := m.decrypt(record)
	endpoint := m.origin + "/webhooks/telegram/bot/" + record.route()
	if workErr == nil {
		call, cancel := context.WithTimeout(ctx, 12*time.Second)
		switch record.Status {
		case "pending":
			workErr = m.setCustomWebhook(call, v, endpoint, []string{"message", "chat_member"})
		case "active":
			matched, upgradeErr := m.upgradeAppealWebhook(call, record, v, endpoint)
			workErr = upgradeErr
			if !matched && workErr == nil {
				cancel()
				// A Bot owner may move their webhook elsewhere. Check again
				// later without modifying the remote endpoint or credentials.
				if _, err := tx.ExecContext(ctx, `UPDATE tenant_custom_bots SET next_retry=? WHERE id=? AND tenant_id=?`, now.Add(15*time.Minute).UnixMilli(), id, record.tenantID); err != nil {
					return err
				}
				return tx.Commit()
			}
		case "disabling":
			// Leave webhooks that the bot owner has already moved to another installation alone.
			var info struct {
				URL string `json:"url"`
			}
			workErr = m.api.CallMethod(call, v.Token, "getWebhookInfo", nil, &info)
			if workErr == nil && info.URL != "" && (info.URL == record.registeredURL || strings.HasPrefix(info.URL, m.origin+"/webhooks/telegram/bot/"+record.queueKey()+"-")) {
				var ok bool
				workErr = m.api.CallMethod(call, v.Token, "deleteWebhook", map[string]any{"drop_pending_updates": false}, &ok)
				if workErr == nil && !ok {
					workErr = ErrCustomUnavailable
				}
			}
			var te *tg.BotAPIError
			if errors.As(workErr, &te) && (te.ErrorCode == 401 || te.ErrorCode == 404) {
				workErr = nil
			}
		}
		cancel()
	}
	if workErr != nil {
		reason := "upstream"
		var apiErr *tg.BotAPIError
		if errors.As(workErr, &apiErr) && apiErr.ErrorCode >= 400 && apiErr.ErrorCode < 500 {
			reason = "rejected"
		}
		delay := time.Minute
		var flood *tg.RetryAfterError
		if errors.As(workErr, &flood) {
			reason = "rate_limited"
			delay = max(delay, time.Duration(min(flood.RetryAfter, 86400)*float64(time.Second)))
		}
		_, err = tx.ExecContext(ctx, `UPDATE tenant_custom_bots SET next_retry=?,last_error=? WHERE id=? AND tenant_id=?`, now.Add(delay).UnixMilli(), reason, id, record.tenantID)
	} else if record.Status == "pending" || record.Status == "active" {
		_, err = tx.ExecContext(ctx, `UPDATE tenant_custom_bots SET status='active',registered_url=?,next_retry=0,last_error='',appeal_updates_v=1 WHERE id=? AND tenant_id=?`, endpoint, id, record.tenantID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE tenant_custom_bots SET status='disabled',registered_url='',credential=NULL,next_retry=0,last_error='' WHERE id=? AND tenant_id=?`, id, record.tenantID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

const customReconcileDue = "c.next_retry<=? AND (c.status IN ('pending','disabling') OR (c.status='active' AND c.appeal_updates_v=0))"

func (m *CustomAccounts) setCustomWebhook(ctx context.Context, v credentials, endpoint string, allowed []string) error {
	var ok bool
	err := m.api.CallMethod(ctx, v.Token, "setWebhook", map[string]any{
		"url": endpoint, "secret_token": v.Secret, "allowed_updates": allowed, "drop_pending_updates": false,
	}, &ok)
	if err == nil && !ok {
		err = ErrCustomUnavailable
	}
	return err
}

func (m *CustomAccounts) upgradeAppealWebhook(ctx context.Context, record customRecord, v credentials, endpoint string) (bool, error) {
	if record.registeredURL != endpoint {
		return false, nil
	}
	var info struct {
		URL     string   `json:"url"`
		Allowed []string `json:"allowed_updates"`
	}
	if err := m.api.CallMethod(ctx, v.Token, "getWebhookInfo", nil, &info); err != nil {
		return false, err
	}
	if info.URL != endpoint {
		return false, nil
	}
	allowed := info.Allowed
	for _, update := range []string{"message", "chat_member"} {
		if !slices.Contains(allowed, update) {
			allowed = append(allowed, update)
		}
	}
	if len(allowed) == len(info.Allowed) {
		return true, nil
	}
	return true, m.setCustomWebhook(ctx, v, endpoint, allowed)
}

func (m *CustomAccounts) process(ctx context.Context, id string) error {
	record, err := readCustom(m.db.Raw().QueryRowContext(ctx, "SELECT "+customColumns+" FROM tenant_custom_bots c JOIN tenants t ON t.id=c.tenant_id WHERE c.id=? AND c.status='active' AND t.status='active'", id))
	if errors.Is(err, ErrCustomInactive) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = m.allowed(ctx, record.tenantID); err != nil {
		if !planEnded(err) {
			return err
		}
		_, err = m.db.Raw().ExecContext(ctx, `UPDATE telegram_webhook_inbox SET status=CASE WHEN status='sending' THEN 'unknown' ELSE 'expired' END,payload='',lease_id=''
			WHERE account_id=? AND bot_id=? AND tenant_id=? AND status IN ('pending','working','sending')`, record.queueKey(), record.BotID, record.tenantID)
		return err
	}
	v, err := m.decrypt(record)
	if err != nil {
		return err
	}
	_, err = m.runtime(record, v).ProcessOne(ctx)
	return err
}

func (m *CustomAccounts) dueIDs(ctx context.Context, q string) ([]string, error) {
	rows, err := m.db.Raw().QueryContext(ctx, q, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (m *CustomAccounts) cycle(ctx context.Context) (bool, error) {
	//nolint:tenantsql // Platform scheduler discovers due account IDs; reconciliation locks the concrete account and scopes each write to its tenant.
	operations, err := m.dueIDs(ctx, `SELECT c.id FROM tenant_custom_bots c JOIN tenants t ON t.id=c.tenant_id AND t.status='active'
		WHERE `+customReconcileDue+` ORDER BY c.next_retry,c.id LIMIT 32`)
	if err != nil {
		return false, err
	}
	due, err := m.dueIDs(ctx, `SELECT c.id FROM telegram_webhook_inbox i JOIN tenant_custom_bots c ON c.id=SUBSTR(i.account_id,8) AND c.bot_id=i.bot_id AND c.tenant_id=i.tenant_id
		JOIN tenants t ON t.id=c.tenant_id AND t.status='active'
		WHERE i.account_id LIKE 'custom-%' AND c.status='active' AND i.status IN ('pending','working','sending') AND i.available_at<=?
		GROUP BY c.id ORDER BY MIN(i.available_at),c.id LIMIT 64`)
	if err != nil {
		return false, err
	}
	group := new(errgroup.Group)
	group.SetLimit(4)
	for _, id := range operations {
		group.Go(func() error { return m.reconcile(ctx, id) })
	}
	for _, id := range due {
		group.Go(func() error { return m.process(ctx, id) })
	}
	return len(operations)+len(due) > 0, group.Wait()
}

func (m *CustomAccounts) Run(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	var cleanup time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		worked, err := m.cycle(ctx)
		wait := time.Second
		if err != nil && ctx.Err() == nil {
			m.logger.Warn("租户 Bot 工作队列暂时不可用")
			wait = 3 * time.Second
		} else if worked {
			wait = 100 * time.Millisecond
		}
		if time.Now().After(cleanup) {
			// The main ingress may be disabled on installations with only custom bots.
			cleaner := Runtime{db: m.db, dialect: m.dialect, now: time.Now}
			_ = cleaner.prune(ctx)
			cleanup = time.Now().Add(time.Minute)
		}
		timer.Reset(wait)
	}
}
