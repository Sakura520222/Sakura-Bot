// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

// Package main 提供 Sakura-Bot 3.0 CI 静态门禁工具 tenant-sql-lint（RFC §4.2）：
// 扫描 Go 源码中面向租户作用域表的 SQL 字符串字面量，检测遗漏 tenant_id 过滤条件的查询/写入。
//
// 用法：
//
//	go run ./cmd/tenant-sql-lint ./internal/platform/... ./internal/modules/...
package main

import (
	"go/ast"
	"go/token"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/singlechecker"
)

// tenantScopedTables 列出受租户隔离约束的核心表（随模块迁入持续扩充）。
var tenantScopedTables = map[string]struct{}{
	"guard_subject_blocks":          {},
	"guard_chat_exemptions":         {},
	"guard_verifier_presence":       {},
	"guard_appeal_drafts":           {},
	"guard_legacy_namespaces":       {},
	"original_wiki_web_tasks":       {},
	"original_wiki_channel_avatars": {},
	"wiki_spaces":                   {},
	"wiki_publication_policies":     {},
	"wiki_space_readers":            {},
	"wiki_space_revisions":          {},
	"wiki_space_evidence":           {},
	"wiki_space_publications":       {},
	"wiki_space_domains":            {},
	"wiki_space_domain_requests":    {},
	"wiki_domain_tickets":           {},
	"wiki_domain_sessions":          {},
	"channel_backfill_cursors":      {},
	"channel_backfill_writes":       {},
	"channel_mapping_public_ids":    {},
	"forward_smart_policies":        {},
	"forward_smart_versions":        {},
	"assistant_group_grants":        {}, "assistant_source_permissions": {}, "assistant_replies": {}, "assistant_reply_parts": {}, "assistant_request_windows": {}, "telegram_dispatch_turns": {},
	"managed_guard_policies":          {},
	"managed_guard_cases":             {},
	"managed_guard_audit":             {},
	"managed_guard_appeals":           {},
	"managed_guard_appeal_prompts":    {},
	"managed_guard_appeal_reviews":    {},
	"communities":                     {},
	"edge_relay_devices":              {},
	"edge_request_nonces":             {},
	"edge_history_jobs":               {},
	"edge_source_origins":             {},
	"tenant_userbots":                 {},
	"userbot_peer_cache":              {},
	"userbot_history_jobs":            {},
	"media_objects":                   {},
	"wiki_media_refs":                 {},
	"mtproto_ingress_receipts":        {},
	"tenant_custom_bots":              {},
	"custom_bot_chat_bindings":        {},
	"team_invitations":                {},
	"team_community_grants":           {},
	"business_roles":                  {},
	"business_role_grants":            {},
	"business_role_audit":             {},
	"team_audit_events":               {},
	"audit_events":                    {},
	"managed_chats":                   {},
	"managed_chat_takeover_requests":  {},
	"managed_chat_takeover_notices":   {},
	"private_knowledge_archives":      {},
	"private_knowledge_sources":       {},
	"private_channel_ai_settings":     {},
	"shared_knowledge_grants":         {},
	"shared_knowledge_indexes":        {},
	"shared_knowledge_refs":           {},
	"shared_knowledge_daily":          {},
	"private_knowledge_source_clocks": {},
	"private_archive_indexes":         {},
	"channel_index_enrollments":       {},
	"channel_index_projection":        {},
	"channel_index_verified_history":  {},
	"external_source_chats":           {},
	"channel_id_migration_map":        {},
	"tenant_configs":                  {},
	"summary_watermarks":              {},
	"interactive_sessions":            {},
	"chat_bind_challenges":            {},
	"forwarding_rules":                {},
	"forward_message_mappings":        {},
	"scheduled_publications":          {},
	"knowledge_spaces":                {},
	"channel_sharing_policies":        {},
	"ai_usage_records":                {},
	"usage_ledger":                    {},
	"billing_accounts":                {},
	"billing_exposures":               {},
	"billing_inference_calls":         {},
	"billing_autopay_consents":        {},
	"billing_auto_charges":            {},
	"billing_wallet_renewals":         {},
	"billing_renewal_versions":        {},
	"billing_stripe_links":            {},
	"billing_stripe_checkouts":        {},
	"billing_stripe_adjustments":      {},
	"billing_stars_checkouts":         {},
	"billing_stars_history_refunds":   {},
	"billing_stars_history_reviews":   {},
	"billing_paddle_adjustments":      {},
	"billing_paddle_checkouts":        {},
	"billing_payment_movements":       {},
	"billing_notices":                 {},
	"agent_policies":                  {},
	"agent_runs":                      {},
	"agent_steps":                     {},
	"agent_drafts":                    {},
	"agent_events":                    {},
	"break_glass_tickets":             {},
	"break_glass_decisions":           {},
	"wiki_space_builds":               {},
	"wiki_space_build_outputs":        {},
	"agents":                          {},
	"workflows":                       {},
	"workflow_signals":                {},
	"workflow_join_receipts":          {},
	"managed_guard_reports":           {},

	"userbot_deleted_member_scans":      {},
	"userbot_deleted_member_scan_items": {},

	"userbot_deleted_member_removals":      {},
	"userbot_deleted_member_removal_items": {},
}

var (
	reSQLVerb          = regexp.MustCompile(`(?i)\b(select|insert|update|delete)\b`)
	reDDL              = regexp.MustCompile(`(?i)^\s*(create|alter|drop)\s+table\b`)
	reTableRef         = regexp.MustCompile(`(?i)\b(?:from|into|update|join)\s+` + "`?" + `([a-z_][a-z0-9_]*)` + "`?")
	rePositionalInsert = regexp.MustCompile(`(?i)\binsert\s+(?:(?:or\s+)?ignore\s+)?into\s+` + "`?" + `([a-z_][a-z0-9_]*)` + "`?" + `\s+values\s*\(`)
)

var Analyzer = &analysis.Analyzer{
	Name: "tenantsql",
	Doc:  "检查访问租户作用域表的 SQL 语句是否显式包含 tenant_id 过滤或写入条件，并禁止无列名列表的位置 INSERT",
	Run:  run,
}

func main() {
	singlechecker.Main(Analyzer)
}

func run(pass *analysis.Pass) (any, error) {
	for _, file := range pass.Files {
		filename := pass.Fset.Position(file.Pos()).Filename
		if strings.HasSuffix(filename, "_test.go") {
			continue
		}
		ignoredLines := collectIgnoredLines(pass.Fset, file)

		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			line := pass.Fset.Position(lit.Pos()).Line
			if ignoredLines[line] || ignoredLines[line-1] {
				return true
			}
			if tbl, badPos := inspectPositionalInsert(val); badPos {
				pass.Reportf(lit.Pos(), "SQL 对表 %q 使用了无显式列名的位置 INSERT ... VALUES，Expand 扩列时会触发 Error 1136，请显式列出写入列名", tbl)
			}
			table, violation := inspectSQL(val)
			if !violation {
				return true
			}
			pass.Reportf(lit.Pos(), "SQL 访问租户表 %q 但未包含 tenant_id 隔离条件（如确为平台级白名单查询请使用 PlatformDB 并注明 //nolint:tenantsql）", table)
			return true
		})
	}
	return nil, nil
}

func inspectPositionalInsert(sqlText string) (string, bool) {
	trimmed := strings.TrimSpace(sqlText)
	if trimmed == "" || reDDL.MatchString(trimmed) {
		return "", false
	}
	m := rePositionalInsert.FindStringSubmatch(trimmed)
	if len(m) < 2 {
		return "", false
	}
	return strings.ToLower(m[1]), true
}

func inspectSQL(sqlText string) (string, bool) {
	trimmed := strings.TrimSpace(sqlText)
	if trimmed == "" || reDDL.MatchString(trimmed) || !reSQLVerb.MatchString(trimmed) {
		return "", false
	}
	matches := reTableRef.FindAllStringSubmatch(trimmed, -1)
	if len(matches) == 0 {
		return "", false
	}
	lower := strings.ToLower(trimmed)
	for _, m := range matches {
		tbl := strings.ToLower(m[1])
		if _, scoped := tenantScopedTables[tbl]; scoped {
			if !strings.Contains(lower, "tenant_id") {
				return tbl, true
			}
		}
	}
	return "", false
}

func collectIgnoredLines(fset *token.FileSet, file *ast.File) map[int]bool {
	out := make(map[int]bool)
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.Contains(c.Text, "nolint:tenantsql") {
				line := fset.Position(c.Pos()).Line
				out[line] = true
			}
		}
	}
	return out
}
