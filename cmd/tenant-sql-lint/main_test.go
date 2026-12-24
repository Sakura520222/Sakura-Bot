// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package main

import "testing"

func TestInspectSQL(t *testing.T) {
	cases := []struct {
		name      string
		sql       string
		wantBad   bool
		wantTable string
	}{
		{
			name:    "带 tenant_id 的查询放行",
			sql:     "SELECT id FROM managed_chats WHERE tenant_id = ? AND id = ?",
			wantBad: false,
		},
		{
			name:      "缺 tenant_id 的查询拦截",
			sql:       "SELECT id FROM managed_chats WHERE id = ?",
			wantBad:   true,
			wantTable: "managed_chats",
		},
		{
			name:      "缺 tenant_id 的更新拦截",
			sql:       "UPDATE tenant_configs SET payload = ? WHERE namespace = ?",
			wantBad:   true,
			wantTable: "tenant_configs",
		},
		{
			name:    "CREATE TABLE DDL 放行",
			sql:     "CREATE TABLE IF NOT EXISTS managed_chats (id CHAR(32) PRIMARY KEY)",
			wantBad: false,
		},
		{
			name:    "非租户系统表放行",
			sql:     "SELECT version FROM schema_migrations ORDER BY version ASC",
			wantBad: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tbl, bad := inspectSQL(tc.sql)
			if bad != tc.wantBad || tbl != tc.wantTable {
				t.Fatalf("inspectSQL(%q) = (%q, %v), want (%q, %v)", tc.sql, tbl, bad, tc.wantTable, tc.wantBad)
			}
		})
	}
}

func TestInspectPositionalInsert(t *testing.T) {
	if tbl, bad := inspectPositionalInsert("INSERT IGNORE INTO wiki_channel_aliases VALUES (?, ?)"); !bad || tbl != "wiki_channel_aliases" {
		t.Fatalf("位置 INSERT 应被拦截，got (%q, %v)", tbl, bad)
	}
	if _, bad := inspectPositionalInsert("INSERT IGNORE INTO wiki_channel_aliases (alias, channel_id) VALUES (?, ?)"); bad {
		t.Fatalf("显式列名 INSERT 应放行")
	}
}
