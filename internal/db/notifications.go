// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/Sakura520222/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package db

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// Notification 对齐 notification_queue 表行（SELECT * 列序）。
// Content 为解析后的 JSON 值：NULL → nil、解析失败 → 原始字符串
// （ParseJSONColumn，对齐 mysql.py:2043-2048 的 try json.loads / except: pass）。
type Notification struct {
	ID               int64
	UserID           int64
	NotificationType string
	Content          any
	Status           string
	CreatedAt        time.Time
	SentAt           sql.NullTime
}

// GetPendingNotifications 获取待发送通知（mysql.py:2025-2054）：
// pending、FIFO、LIMIT 50。运维红线（行为规格 §3.3）：通知队列保持
// 单消费者——QA 只允许单实例轮询，不加 FOR UPDATE SKIP LOCKED。
func (m *Manager) GetPendingNotifications(ctx context.Context, limit int) ([]Notification, error) {
	tid, e := queueTenant(ctx)
	if e != nil {
		return nil, e
	}
	rows, err := m.DB.QueryContext(ctx, `
                        SELECT id, user_id, notification_type, content, status, created_at, sent_at
                        FROM notification_queue
                        WHERE tenant_id=? AND status = 'pending'
                        ORDER BY created_at ASC,id ASC
                        LIMIT ?
                    `, tid, limit)
	if err != nil {
		slog.Error(fmt.Sprintf("获取待发送通知失败: %T: %s", err, err))
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // 只读游标

	var out []Notification
	for rows.Next() {
		var (
			n       Notification
			content []byte
		)
		if err := rows.Scan(&n.ID, &n.UserID, &n.NotificationType, &content,
			&n.Status, &n.CreatedAt, &n.SentAt); err != nil {
			slog.Error(fmt.Sprintf("获取待发送通知失败: %T: %s", err, err))
			return nil, err
		}
		n.Content = ParseJSONColumn(content)
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		slog.Error(fmt.Sprintf("获取待发送通知失败: %T: %s", err, err))
		return nil, err
	}
	return out, nil
}

// UpdateNotificationStatus 更新通知状态（mysql.py:2056-2077）：
// SET status=?, sent_at=NOW()——sent 与 failed 共用同一 UPDATE（QA 侧
// 发送失败同样标 failed 不重试，行为规格 §2.10 / R17）。
func (m *Manager) UpdateNotificationStatus(ctx context.Context, notificationID int64, status string) error {
	tid, e := queueTenant(ctx)
	if e != nil {
		return e
	}
	if _, err := m.DB.ExecContext(ctx, `
                        UPDATE notification_queue
                        SET status = ?, sent_at = NOW()
                        WHERE tenant_id=? AND id = ?
                    `, status, tid, notificationID); err != nil {
		slog.Error(fmt.Sprintf("更新通知状态失败: %T: %s", err, err))
		return err
	}

	slog.Info(fmt.Sprintf("更新通知状态: id=%d, status=%s", notificationID, status))
	return nil
}

// CleanupOldNotifications 清理旧通知记录（mysql.py:2079-2098）：
// 仅删除 sent/failed 且超过 days 天的行，返回删除行数。
func (m *Manager) CleanupOldNotifications(ctx context.Context, days int) (int64, error) {
	tid, e := queueTenant(ctx)
	if e != nil {
		return 0, e
	}
	cutoff := MysqlDatetime(NowUTC().Add(-time.Duration(days) * 24 * time.Hour))

	res, err := m.DB.ExecContext(ctx, `
                        DELETE FROM notification_queue
                        WHERE tenant_id=? AND created_at < ? AND status IN ('sent', 'failed')
                    `, tid, cutoff)
	if err != nil {
		slog.Error(fmt.Sprintf("清理旧通知失败: %T: %s", err, err))
		return 0, err
	}

	deleted, err := res.RowsAffected()
	if err != nil {
		slog.Error(fmt.Sprintf("清理旧通知失败: %T: %s", err, err))
		return 0, err
	}

	slog.Info(fmt.Sprintf("清理旧通知: 删除 %d 条记录", deleted))
	return deleted, nil
}
func queueTenant(ctx context.Context) (string, error) {
	if tc, ok := tenant.FromContext(ctx); ok {
		return tc.TenantID, nil
	}
	if tenant.ContextProvided(ctx) {
		return "", tenant.ErrMissingTenantContext
	}
	return tenant.DefaultTenantID, nil
}
func (m *Manager) ensureQueueScope(ctx context.Context) error {
	c, e := m.DB.Conn(ctx)
	if e != nil {
		return e
	}
	defer c.Close()
	for _, table := range []string{"request_queue", "notification_queue"} {
		if e = database.EnsureColumn(ctx, c, table, "tenant_id", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '"+tenant.DefaultTenantID+"', ALGORITHM=INSTANT"); e != nil {
			return e
		}
	}
	return nil
}

// BeginNotificationDelivery commits the non-idempotent send boundary before
// handing the message to Telegram. Only this tenant's pending record can win.
func (m *Manager) BeginNotificationDelivery(ctx context.Context, id int64) (bool, error) {
	tid, e := queueTenant(ctx)
	if e != nil {
		return false, e
	}
	res, e := m.DB.ExecContext(ctx, `UPDATE notification_queue SET status='sending',sent_at=UTC_TIMESTAMP() WHERE tenant_id=? AND id=? AND status='pending'`, tid, id)
	if e != nil {
		return false, e
	}
	n, e := res.RowsAffected()
	return n == 1, e
}
func (m *Manager) FinishNotificationDelivery(ctx context.Context, id int64, status string) error {
	tid, e := queueTenant(ctx)
	if e != nil {
		return e
	}
	if status != "sent" && status != "failed" && status != "unknown" {
		return fmt.Errorf("invalid notification delivery outcome")
	}
	res, e := m.DB.ExecContext(ctx, `UPDATE notification_queue SET status=?,sent_at=UTC_TIMESTAMP() WHERE tenant_id=? AND id=? AND status='sending'`, status, tid, id)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e == nil && n != 1 {
		return fmt.Errorf("notification receipt changed")
	}
	return e
}

// Only the active QA singleton calls this before it starts its notification job.
func (m *Manager) RecoverNotificationDeliveries(ctx context.Context) error {
	tid, e := queueTenant(ctx)
	if e != nil {
		return e
	}
	_, e = m.DB.ExecContext(ctx, `UPDATE notification_queue SET status='unknown' WHERE tenant_id=? AND status='sending'`, tid)
	return e
}
