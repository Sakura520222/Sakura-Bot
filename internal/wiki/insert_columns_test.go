// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package wiki

import (
	"fmt"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Wiki 的写入路径几乎全部只在 MySQL 集成测试里执行（未配置 MYSQL_TEST_DSN 时整体跳过），
// 「列名拼错」「列数与 VALUES 不一致」这类错误在本地测试中不会暴露，却会在生产上直接让词条构建失败。
// 本测试不依赖数据库：从包内真实源码提取每一条 INSERT ... VALUES，对照 SchemaStatements 的列定义逐条校验，
// 从而在本地就能拦住引用了不存在的列、占位符与列数不符，以及被 CI 门禁禁止的无列名位置 INSERT。

var (
	reInsertHead  = regexp.MustCompile("(?is)\\binsert\\s+(?:ignore\\s+)?into\\s+`?([a-z_][a-z0-9_]*)`?\\s*(\\(([^()]*)\\))?\\s*(values\\s*\\(|select\\b|set\\b)")
	reCreateTable = regexp.MustCompile("(?is)^\\s*create\\s+table\\s+(?:if\\s+not\\s+exists\\s+)?`?([a-z_][a-z0-9_]*)`?\\s*\\(")
	reAlterAddCol = regexp.MustCompile("(?is)^\\s*alter\\s+table\\s+`?([a-z_][a-z0-9_]*)`?\\s+add\\s+column\\s+`?([a-z_][a-z0-9_]*)`?")
)

type insertStatement struct {
	file       string
	line       int
	table      string
	columns    []string
	nValues    int
	positional bool
}

// splitTopLevel 按深度为 0 的逗号切分表达式列表（忽略括号内部的逗号）。
func splitTopLevel(body string) []string {
	out := make([]string, 0, 8)
	depth, start := 0, 0
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(body[start:i]))
				start = i + 1
			}
		}
	}
	if rest := strings.TrimSpace(body[start:]); rest != "" {
		out = append(out, rest)
	}
	return out
}

// matchingParen 返回 openIdx 处左括号对应的右括号下标；找不到返回 -1。
func matchingParen(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func identifier(name string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(name), "`"))
}

// schemaColumns 解析建表语句与追加列迁移，得到每张表的列名集合。
func schemaColumns(t *testing.T) map[string]map[string]bool {
	t.Helper()
	out := make(map[string]map[string]bool)
	add := func(table, column string) {
		if out[table] == nil {
			out[table] = make(map[string]bool)
		}
		out[table][column] = true
	}
	statements := append([]string(nil), SchemaStatements...)
	// Externalized Wiki image references are owned by the versioned platform schema.
	for _, migration := range tenantstore.P0Migrations() {
		if migration.Name == "tenant_media_objects" || migration.Name == "original_wiki_web_tasks" {
			statements = append(statements, migration.UpStatements...)
		}
	}
	for _, stmt := range statements {
		m := reCreateTable.FindStringSubmatch(stmt)
		if m == nil {
			continue
		}
		table := identifier(m[1])
		open := strings.Index(stmt, "(")
		close := matchingParen(stmt, open)
		if open < 0 || close < 0 {
			t.Fatalf("无法解析建表语句的括号范围: %s", table)
		}
		for _, def := range splitTopLevel(stmt[open+1 : close]) {
			lower := strings.ToLower(def)
			if strings.HasPrefix(lower, "primary key") || strings.HasPrefix(lower, "foreign key") ||
				strings.HasPrefix(lower, "index ") || strings.HasPrefix(lower, "unique") ||
				strings.HasPrefix(lower, "constraint") || strings.HasPrefix(lower, "key ") {
				continue
			}
			name := def
			if i := strings.IndexAny(name, " \t\r\n"); i >= 0 {
				name = name[:i]
			}
			if column := identifier(name); column != "" {
				add(table, column)
			}
		}
	}
	for _, stmt := range AdditiveAlterStatements {
		if m := reAlterAddCol.FindStringSubmatch(stmt); m != nil {
			add(identifier(m[1]), identifier(m[2]))
		}
	}
	return out
}

// stringExprValue 求值由字符串字面量经 + 拼接而成的常量表达式。
func stringExprValue(e ast.Expr) (string, bool) {
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(v.Value)
		return s, err == nil
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			return "", false
		}
		left, ok := stringExprValue(v.X)
		if !ok {
			return "", false
		}
		right, ok := stringExprValue(v.Y)
		if !ok {
			return "", false
		}
		return left + right, true
	case *ast.ParenExpr:
		return stringExprValue(v.X)
	}
	return "", false
}

func markOperands(e ast.Expr, operands map[ast.Expr]bool) {
	operands[e] = true
	switch v := e.(type) {
	case *ast.BinaryExpr:
		markOperands(v.X, operands)
		markOperands(v.Y, operands)
	case *ast.ParenExpr:
		markOperands(v.X, operands)
	}
}

// outermostStringExprs 返回文件中最外层的字符串常量表达式。
// 字符串经 + 拼接（含 a + b + c 的嵌套形式）时只有最外层节点代表完整语句；
// 内层节点与作为操作数的字面量不能单独参与提取，否则语句片段会被误当成完整语句。
func outermostStringExprs(file *ast.File) []ast.Expr {
	concats := make(map[*ast.BinaryExpr]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		if bin, ok := n.(*ast.BinaryExpr); ok && bin.Op == token.ADD {
			if _, isStr := stringExprValue(bin); isStr {
				concats[bin] = true
			}
		}
		return true
	})
	operands := make(map[ast.Expr]bool)
	for c := range concats {
		// 只把拼接节点的两个操作数标记为「内层」，节点自身保留为最外层候选。
		markOperands(c.X, operands)
		markOperands(c.Y, operands)
	}

	var outer []ast.Expr
	ast.Inspect(file, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.BasicLit:
			if v.Kind == token.STRING && !operands[v] {
				outer = append(outer, v)
			}
		case *ast.BinaryExpr:
			if concats[v] && !operands[v] {
				outer = append(outer, v)
			}
		}
		return true
	})
	return outer
}

// collectInsertStatements 从包内非测试源码中提取 INSERT ... VALUES 语句，返回语句列表与检查过的字符串常量数量。
func collectInsertStatements(t *testing.T) ([]insertStatement, int) {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 {
		t.Fatalf("期望解析出 1 个包，实际 %d", len(pkgs))
	}

	var out []insertStatement
	checked := 0
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			for _, expr := range outermostStringExprs(file) {
				value, ok := stringExprValue(expr)
				if !ok {
					continue
				}
				checked++
				line := fset.Position(expr.Pos()).Line
				for _, m := range reInsertHead.FindAllStringSubmatchIndex(value, -1) {
					// 捕获组：1=表名 [2,3]；2=(列清单) [4,5]；3=列清单 [6,7]；4=VALUES/SELECT/SET [8,9]。
					verb := value[m[8]:m[9]]
					if !strings.HasPrefix(strings.ToLower(verb), "values") {
						continue // INSERT ... SELECT / INSERT ... SET 不在此校验范围
					}
					hasColumnList := m[4] >= 0
					stmt := insertStatement{
						file: name, line: line, table: identifier(value[m[2]:m[3]]), positional: !hasColumnList,
					}
					if hasColumnList {
						for _, col := range splitTopLevel(value[m[6]:m[7]]) {
							stmt.columns = append(stmt.columns, identifier(col))
						}
					}
					open := m[8] + strings.Index(verb, "(")
					if close := matchingParen(value, open); close > 0 {
						for _, v := range splitTopLevel(value[open+1 : close]) {
							if v != "" {
								stmt.nValues++
							}
						}
					}
					out = append(out, stmt)
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].file != out[j].file {
			return out[i].file < out[j].file
		}
		return out[i].line < out[j].line
	})
	return out, checked
}

func TestInsertStatementsMatchSchemaColumns(t *testing.T) {
	columns := schemaColumns(t)
	stmts, literals := collectInsertStatements(t)
	if literals == 0 || len(stmts) < 19 {
		t.Fatalf("未提取到足够的 INSERT 语句（literals=%d inserts=%d），提取逻辑可能失效", literals, len(stmts))
	}
	if len(columns) < 30 {
		t.Fatalf("DDL 列解析结果过少（%d 张表），解析逻辑可能失效", len(columns))
	}
	t.Logf("已校验 %d 条 INSERT ... VALUES（扫描 %d 个字符串常量，%d 张表）", len(stmts), literals, len(columns))

	seenTables := make(map[string]bool)
	for _, stmt := range stmts {
		seenTables[stmt.table] = true
		where := fmt.Sprintf("%s:%d INSERT INTO %s", stmt.file, stmt.line, stmt.table)
		tableCols, known := columns[stmt.table]
		if !known {
			t.Errorf("%s 引用了 SchemaStatements 中不存在的表", where)
			continue
		}
		if stmt.positional {
			t.Errorf("%s 使用无列名的位置 INSERT：表新增列后会触发列数不匹配，必须显式列出列名", where)
			continue
		}
		for _, col := range stmt.columns {
			if !tableCols[col] {
				t.Errorf("%s 引用了表 %s 中不存在的列 %q", where, stmt.table, col)
			}
		}
		if len(stmt.columns) != stmt.nValues {
			t.Errorf("%s 列数与 VALUES 表达式个数不一致：columns=%d values=%d", where, len(stmt.columns), stmt.nValues)
		}
	}

	// 曾使用位置 INSERT 的 9 张表必须全部被提取并校验到，否则说明提取没有覆盖到这次改写的语句。
	for _, table := range []string{
		"wiki_profile_cache", "wiki_entity_aliases", "wiki_dirty_pages", "wiki_facts",
		"wiki_revision_claims", "wiki_publication_pages", "wiki_slug_aliases", "wiki_schema",
		"wiki_legacy_login_replays",
	} {
		if !seenTables[table] {
			t.Errorf("未能从源码提取到表 %s 的 INSERT 语句，校验未覆盖到它", table)
		}
	}
}

// TestInsertColumnExtractorDetectsDefects 用构造的源码确认提取器确实能发现三类缺陷，
// 避免上面的校验因为提取失效而「永远通过」。
func TestInsertColumnExtractorDetectsDefects(t *testing.T) {
	const source = `
package sample

const q1 = "INSERT INTO wiki_facts (id, channel_id, page_id, chunk_id, source_hash, no_such_col) VALUES (?, ?, ?, ?, ?, ?)"
const q2 = "INSERT INTO wiki_facts (id, channel_id) VALUES (?, ?, ?)"
const q3 = "INSERT IGNORE INTO wiki_facts VALUES (?, ?, ?, ?, ?, ?)"
const q4 = "INSERT INTO wiki_dirty_pages (channel_id, page_id) VALUES (?, ?)"
const q5 = "INSERT INTO wiki_dirty_pages" + " (channel_id, page_id)" + " VALUES (?, ?)"
const q6 = "INSERT INTO wiki_publication_edges SELECT ?, edge_id FROM wiki_publication_edges WHERE publication_id=?"
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	columns := schemaColumns(t)

	var stmts []insertStatement
	for _, expr := range outermostStringExprs(file) {
		value, _ := stringExprValue(expr)
		for _, m := range reInsertHead.FindAllStringSubmatchIndex(value, -1) {
			if !strings.HasPrefix(strings.ToLower(value[m[8]:m[9]]), "values") {
				continue
			}
			stmt := insertStatement{line: fset.Position(expr.Pos()).Line, table: identifier(value[m[2]:m[3]]), positional: m[4] < 0}
			if !stmt.positional {
				for _, col := range splitTopLevel(value[m[6]:m[7]]) {
					stmt.columns = append(stmt.columns, identifier(col))
				}
			}
			open := m[8] + strings.Index(value[m[8]:m[9]], "(")
			if close := matchingParen(value, open); close > 0 {
				for _, v := range splitTopLevel(value[open+1 : close]) {
					if v != "" {
						stmt.nValues++
					}
				}
			}
			stmts = append(stmts, stmt)
		}
	}
	if len(stmts) != 5 {
		t.Fatalf("应提取到 5 条 INSERT ... VALUES（q6 为 INSERT ... SELECT 不计），实际 %d: %+v", len(stmts), stmts)
	}

	// q1：引用不存在的列。
	if known := columns["wiki_facts"][stmts[0].columns[5]]; known || len(stmts[0].columns) != 6 {
		t.Fatalf("q1 应解析出 6 列且末列不存在: %+v", stmts[0])
	}
	// q2：列数与 VALUES 不一致。
	if len(stmts[1].columns) == stmts[1].nValues {
		t.Fatalf("q2 应检测到列数与 VALUES 个数不一致: %+v", stmts[1])
	}
	// q3：无列名的位置 INSERT。
	if !stmts[2].positional {
		t.Fatalf("q3 应被识别为位置 INSERT: %+v", stmts[2])
	}
	// q4、q5（三段式拼接）：合法语句，列均存在且个数吻合。
	for _, idx := range []int{3, 4} {
		s := stmts[idx]
		if s.positional || len(s.columns) != 2 || s.nValues != 2 {
			t.Fatalf("合法语句解析异常: %+v", s)
		}
		for _, col := range s.columns {
			if !columns[s.table][col] {
				t.Fatalf("合法语句引用了不存在的列 %s.%s", s.table, col)
			}
		}
	}
}
