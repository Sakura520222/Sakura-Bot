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
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// testManager 为每个集成测试创建独立的 MySQL 库。
// 全局配额聚合和预留回收不能与并行测试共享数据。
func testManager(t *testing.T) *Manager {
	t.Helper()
	m := rawTestManager(t)
	if err := m.InitDatabase(t.Context()); err != nil {
		t.Fatalf("初始化业务表失败: %v", err)
	}
	return m
}

func rawTestManager(t *testing.T) *Manager {
	t.Helper()
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN 未设置，跳过 MySQL 集成测试")
	}

	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("解析 MySQL 测试 DSN 失败: %v", err)
	}
	cfg.DBName, cfg.ParseTime, cfg.Loc = "", true, time.UTC
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatalf("连接 MySQL 测试服务器失败: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	ctx := t.Context()
	if err := admin.PingContext(ctx); err != nil {
		t.Skipf("MySQL 测试库不可达: %v", err)
	}

	name := fmt.Sprintf("sakura_db_test_%d_%d", os.Getpid(), uniqueUserID())
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4"); err != nil {
		t.Fatalf("创建隔离测试库失败: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE `"+name+"`"); err != nil {
			t.Errorf("清理隔离测试库失败: %v", err)
		}
	})

	cfg.DBName = name
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatalf("打开隔离测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	return newFromDB(db, nil)
}

// cleanupQuota 注册测试结束后清理指定用户的配额行。
func cleanupQuota(t *testing.T, m *Manager, userID int64) {
	t.Cleanup(func() {
		_, _ = m.DB.Exec("DELETE FROM usage_quota WHERE user_id = ?", userID)
	})
}

// TestQuotaReserveLimitRefund 覆盖：预留 → 达限拒绝 → 退款幂等
// （usage_count>0 条件，两次退不出负）→ 总用量聚合 → 管理员直通不落行。
func TestQuotaReserveLimitRefund(t *testing.T) {
	m := testManager(t)
	ctx := context.Background()
	uid := uniqueUserID()

	cleanupQuota(t, m, uid)
	totalBefore, err := m.GetTotalDailyUsage(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	// 预留：1/3 → 2/3 → 3/3，remaining 递减。
	wantRemaining := []int64{2, 1, 0}
	for i, want := range wantRemaining {
		r := m.CheckAndIncrementQuota(ctx, uid, 3, false)
		if !r.Allowed {
			t.Fatalf("第 %d 次预留被拒: %+v", i+1, r)
		}
		if r.Remaining != want || r.Used != int64(i+1) || r.IsAdmin {
			t.Fatalf("第 %d 次预留结果不符: %+v", i+1, r)
		}
	}

	// 达限拒绝：used=3，daily_limit 回显。
	r := m.CheckAndIncrementQuota(ctx, uid, 3, false)
	if r.Allowed || r.Used != 3 || r.DailyLimit != 3 || r.Remaining != 0 {
		t.Fatalf("达限后应拒绝: %+v", r)
	}

	// 旧配额接口每次退回一个占用，退完三次后保持零值。
	// 消息级幂等由 ReserveMessage / FinishReservation 的持久化消息键保证。
	for i := 0; i < 3; i++ {
		if ok, err := m.RefundQuota(ctx, uid, ""); err != nil || !ok {
			t.Fatalf("第 %d 次退款应成功: ok=%v err=%v", i+1, ok, err)
		}
	}
	if ok, err := m.RefundQuota(ctx, uid, ""); err != nil || ok {
		t.Fatalf("额度退完后应无副作用: ok=%v err=%v", ok, err)
	}
	var usage int
	if err := m.DB.QueryRow("SELECT usage_count FROM usage_quota WHERE user_id=? AND query_date=?",
		uid, QuotaDate(time.Now())).Scan(&usage); err != nil {
		t.Fatalf("查询余额失败: %v", err)
	}
	if usage != 0 {
		t.Fatalf("退款后 usage_count 应为 0，实际 %d", usage)
	}

	// 无记录用户退款：false 且无副作用。
	if ok, err := m.RefundQuota(ctx, uid+1, ""); err != nil || ok {
		t.Fatalf("无记录退款应返回 false: ok=%v err=%v", ok, err)
	}

	// 本用户退完额度后，总用量恢复到预留前。
	total, err := m.GetTotalDailyUsage(ctx, "")
	if err != nil || total != totalBefore {
		t.Fatalf("退款后总用量错误: total=%d want=%d err=%v", total, totalBefore, err)
	}

	// 管理员直通：不落行。
	adminID := uid + 2
	ra := m.CheckAndIncrementQuota(ctx, adminID, 3, true)
	if !ra.Allowed || ra.Remaining != -1 || ra.Used != 0 || !ra.IsAdmin {
		t.Fatalf("管理员应直通: %+v", ra)
	}
	var count int
	if err := m.DB.QueryRow("SELECT COUNT(*) FROM usage_quota WHERE user_id=?", adminID).Scan(&count); err != nil {
		t.Fatalf("查询管理员配额行失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("管理员不应产生配额行，实际 %d 行", count)
	}
}

// TestDBVersion 覆盖 db_version 读取：init 后版本应为 6。
func TestDBVersion(t *testing.T) {
	m := testManager(t)
	v, err := m.DBVersion(context.Background())
	if err != nil {
		t.Fatalf("读取 db_version 失败: %v", err)
	}
	if v != 6 {
		t.Fatalf("db_version 应为 6，实际 %d", v)
	}
}

// uniqueUserID 生成测试用唯一用户 ID（纳秒时间戳，避免污染历史数据）。
func uniqueUserID() int64 {
	return time.Now().UnixNano()
}
