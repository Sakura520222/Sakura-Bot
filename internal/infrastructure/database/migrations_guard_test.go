// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package database

import (
	"errors"
	"fmt"
	"testing"

	"github.com/go-sql-driver/mysql"
)

// TestIsDuplicateDDLError 确认只有「列/索引已存在」才被当作幂等成功：
// 数据重复（1062）与普通错误仍必须上抛，否则会掩盖真实的迁移失败。
func TestIsDuplicateDDLError(t *testing.T) {
	dupColumn := &mysql.MySQLError{Number: 1060, Message: "Duplicate column name 'tenant_id'"}
	dupKey := &mysql.MySQLError{Number: 1061, Message: "Duplicate key name 'uq_mod_cases_tenant_event'"}
	for _, err := range []error{dupColumn, dupKey, fmt.Errorf("执行迁移失败: %w", dupKey)} {
		if !isDuplicateDDLError(err) {
			t.Fatalf("已存在的列/索引应视为幂等成功: %v", err)
		}
	}
	for _, err := range []error{
		nil,
		errors.New("Duplicate column name 'tenant_id'"),
		&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"},
		&mysql.MySQLError{Number: 1146, Message: "Table doesn't exist"},
	} {
		if isDuplicateDDLError(err) {
			t.Fatalf("非幂等错误不得被吞掉: %v", err)
		}
	}
}

// TestSQLModeValueIsSafeToInline 确认允许内联进 SET sql_mode 的取值仅含模式名分隔字符，
// 服务器返回异常取值时拒绝下发，而不是拼出可被注入的语句。
func TestSQLModeValueIsSafeToInline(t *testing.T) {
	for _, ok := range []string{
		"STRICT_TRANS_TABLES",
		"ONLY_FULL_GROUP_BY,STRICT_TRANS_TABLES,NO_ZERO_IN_DATE,NO_ENGINE_SUBSTITUTION",
		"ANSI_QUOTES, ERROR_FOR_DIVISION_BY_ZERO",
	} {
		if !reSQLModeValue.MatchString(ok) {
			t.Fatalf("合法 sql_mode 取值应被接受: %q", ok)
		}
	}
	for _, bad := range []string{
		"",
		"STRICT_TRANS_TABLES'",
		"STRICT_TRANS_TABLES'; DROP TABLE tenants --",
		"STRICT_TRANS_TABLES\\",
		"strict;select 1",
	} {
		if reSQLModeValue.MatchString(bad) {
			t.Fatalf("异常 sql_mode 取值应被拒绝: %q", bad)
		}
	}
}
