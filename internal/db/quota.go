// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package db

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

// QuotaResult 对齐 mysql.py check_and_increment_quota / quota_manager 的
// 结果字典字段。Error 非空对应 Python {"allowed": false, "error": str(e)}
// 分支（DailyLimit/Used 等字段此时为零值，与缺键一致）。
type QuotaResult struct {
	ReservationID    string
	SiteUsed         int64
	SiteLimitReached bool
	Allowed          bool   // 是否允许
	Remaining        int64  // 今日剩余；管理员为 -1
	Used             int64  // 已用次数
	DailyLimit       int64  // 本次检查的用户限额
	IsAdmin          bool   // 管理员直通分支为 true
	Error            string // 数据库异常文案（Python 的 "error" 键）
}

func (m *Manager) GetQuotaUsage(ctx context.Context, user int64, date string) (used int64, reset sql.NullTime, e error) {
	if date == "" {
		date = QuotaDate(time.Now())
	}
	e = m.qaRead(ctx, func(q qaTx) error { var e error; used, reset, e = q.usage(user, date); return e })
	return
}

func (m *Manager) CheckAndIncrementQuota(ctx context.Context, user, limit int64, admin bool) QuotaResult {
	return m.CheckFreeQuota(ctx, user, limit, math.MaxInt64, admin)
}

// The original free-only interface has no message key. User-facing AI turns
// use ReserveMessageOnDay and finish the exact durable reservation instead.
func (m *Manager) CheckFreeQuota(ctx context.Context, user, limit, totalLimit int64, admin bool) (out QuotaResult) {
	if admin && user > 0 {
		s, e := qaScopeFrom(ctx)
		if e == nil && !s.original() {
			e = m.qaRead(ctx, func(qaTx) error { return nil })
		}
		if e != nil {
			return QuotaResult{Error: e.Error()}
		}
		return QuotaResult{Allowed: true, IsAdmin: true, Remaining: -1}
	}
	day := QuotaDate(time.Now())
	id := "free-api:" + database.NewUUIDv7Hex()
	e := m.qaWrite(ctx, true, func(q qaTx) error {
		out = QuotaResult{DailyLimit: limit}
		n, e := q.dayCount(day)
		if e != nil {
			return e
		}
		if n >= totalLimit {
			out.SiteUsed = n
			out.SiteLimitReached = true
			return errQADenied
		}
		if e = q.actor(user); e != nil {
			return e
		}
		used, _, e := q.usage(user, day)
		if e != nil {
			return e
		}
		out.Used = used
		if used >= limit {
			return errQADenied
		}
		if e = q.free(user, day); e != nil {
			return e
		}
		if e = q.change("UPDATE "+q.table(qaDays)+" SET messages=messages+1 WHERE "+qaWhere+" AND billing_day=?", q.args(day)...); e != nil {
			return e
		}
		if e = q.exec("INSERT INTO "+q.table(qaReservations)+"("+qaColumns+",id,user_id,query_date,source,state,turn_id) VALUES(?,?,?,?,?,'free','completed','free-api')", q.args(id, user, day)...); e != nil {
			return e
		}
		out.ReservationID = id
		out.SiteUsed = n + 1
		out.Allowed = true
		out.Used++
		out.Remaining = limit - out.Used
		return nil
	})
	if e != nil {
		return QuotaResult{Error: e.Error()}
	}
	return
}

func (m *Manager) RefundQuota(ctx context.Context, user int64, date string) (refunded bool, e error) {
	return m.refundFree(ctx, user, date, "")
}

// RefundFreeReceipt is the idempotent form of the historical free-only API.
func (m *Manager) RefundFreeReceipt(ctx context.Context, user int64, date, id string) (bool, error) {
	if !validQAKey(id) {
		return false, errors.New("invalid free quota receipt")
	}
	if date == "" {
		e := m.qaRead(ctx, func(q qaTx) error {
			return q.row("SELECT CAST(query_date AS CHAR) FROM qa_tenant_reservations WHERE "+qaWhere+" AND id=? AND user_id=? AND turn_id='free-api'", q.args(id, user)...).Scan(&date)
		})
		if errors.Is(e, sql.ErrNoRows) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
	}
	return m.refundFree(ctx, user, date, id)
}
func (m *Manager) refundFree(ctx context.Context, user int64, date, requested string) (refunded bool, e error) {
	if date == "" {
		date = QuotaDate(time.Now())
	}
	e = m.qaWrite(ctx, false, func(q qaTx) error {
		refunded = false
		total, e := q.dayCount(date)
		if e != nil {
			return e
		}
		if e = q.actor(user); e != nil {
			return e
		}
		// Only free-only API receipts are eligible here; anonymous counter
		// decrements must never refund an active Telegram or Wiki reservation.
		query := "SELECT id FROM qa_tenant_reservations WHERE " + qaWhere + " AND user_id=? AND query_date=? AND turn_id='free-api' AND state='completed' AND id LIKE 'free-api:%'"
		args := q.args(user, date)
		if requested != "" {
			query += " AND id=?"
			args = append(args, requested)
		}
		var id string
		e = q.row(query+" ORDER BY id DESC LIMIT 1", args...).Scan(&id)
		if errors.Is(e, sql.ErrNoRows) {
			return errQADenied
		}
		if e != nil {
			return e
		}
		used, _, e := q.usage(user, date)
		if e != nil {
			return e
		}
		if used <= 0 || total <= 0 {
			return errQADenied
		}
		if e = q.change("UPDATE "+q.table(qaUsage)+" SET usage_count=usage_count-1 WHERE "+qaWhere+" AND user_id=? AND query_date=? AND usage_count>0", q.args(user, date)...); e != nil {
			return e
		}
		if e = q.change("UPDATE "+q.table(qaDays)+" SET messages=messages-1 WHERE "+qaWhere+" AND billing_day=? AND messages>0", q.args(date)...); e != nil {
			return e
		}
		if e = q.change("UPDATE "+q.table(qaReservations)+" SET state='refunded' WHERE "+qaWhere+" AND id=? AND user_id=? AND state='completed'", q.args(id, user)...); e != nil {
			return e
		}
		refunded = true
		return nil
	})
	return
}
func (m *Manager) GetTotalDailyUsage(ctx context.Context, date string) (n int64, e error) {
	if date == "" {
		date = QuotaDate(time.Now())
	}
	e = m.qaRead(ctx, func(q qaTx) error {
		return q.row("SELECT COALESCE(SUM(usage_count),0) FROM "+q.table(qaUsage)+" WHERE "+qaWhere+" AND query_date=?", q.args(date)...).Scan(&n)
	})
	return
}

func (m *Manager) ResetQuotaIfNewDay(ctx context.Context, user int64) {
	var latest string
	e := m.qaRead(ctx, func(q qaTx) error {
		return q.row("SELECT query_date FROM "+q.table(qaUsage)+" WHERE "+qaWhere+" AND user_id=? ORDER BY query_date DESC LIMIT 1", q.args(user)...).Scan(&latest)
	})
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		slog.Error("读取配额日期失败", "error", e)
		return
	}
	if latest != "" && latest != QuotaDate(time.Now()) {
		slog.Info("检测到新的一天，重置用户配额", "user", user)
	}
}
