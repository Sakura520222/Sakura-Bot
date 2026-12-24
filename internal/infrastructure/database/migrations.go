// Copyright 2026 Sakura-Bot
//
// 本项目采用 GNU Affero General Public License Version 3.0 (AGPL-3.0) 许可
//
// - 署名：必须提供本项目的原始来源链接
// - 相同方式共享：衍生作品必须采用相同的许可证
//
// 本项目源代码：https://github.com/CherrySakura0321/Sakura-Bot
// 许可证全文：参见 LICENSE 文件

package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Dialect 标识迁移执行器的 SQL 方言（生产为 MySQL，单测可切 SQLite）。
type Dialect string

const (
	DialectMySQL  Dialect = "mysql"
	DialectSQLite Dialect = "sqlite"

	// DefaultMigrationLockName 是 MySQL 分布式迁移锁名（RFC §4.3.1）。
	DefaultMigrationLockName = "sakura_schema_migration"
	// DefaultMigrationLockTimeoutSeconds 是迁移锁默认等待超时（秒）。
	DefaultMigrationLockTimeoutSeconds = 30
)

var (
	// ErrDestructiveDDLBlocked 禁止在版本化迁移中直接执行 DROP TABLE 或清空 sql_mode。
	ErrDestructiveDDLBlocked = errors.New("迁移包含被禁止的破坏性 DDL（DROP TABLE 或 SET sql_mode = ''）")
	// ErrChecksumMismatch 已应用迁移的校验和与当前定义不一致。
	ErrChecksumMismatch = errors.New("已应用数据库迁移的校验和漂移")
	// ErrMigrationLockFailed 获取分布式迁移锁失败。
	ErrMigrationLockFailed = errors.New("获取分布式数据库迁移锁失败")
)

var (
	reDropTable   = regexp.MustCompile(`(?i)\bdrop\s+table\b`)
	reClearSQLMod = regexp.MustCompile(`(?i)\bset\s+(?:session\s+)?sql_mode\s*=\s*['"]\s*['"]`)
	// reSQLModeValue 约束允许内联进 SET sql_mode 的取值：仅由逗号分隔的字母、数字、下划线与空格组成。
	reSQLModeValue = regexp.MustCompile(`^[A-Za-z0-9_, ]+$`)
)

// Migration 描述一个不可变编号的版本化数据库迁移单元。
type Migration struct {
	Version     int
	Name        string
	Description string
	// UpStatements 是顺序执行的 DDL/DML 语句（用于静态校验和与安全扫描）。
	UpStatements []string
	// UpFunc 用于需要读取 INFORMATION_SCHEMA 等动态判断的幂等迁移。
	UpFunc func(ctx context.Context, conn *sql.Conn) error
	// DownStatements 记录配套回滚或前向补偿语句（供文档与运维工具审查）。
	DownStatements []string
	// AllowDestructiveContract 仅在显式批准的 Contract 阶段迁移中放行 DROP TABLE。
	AllowDestructiveContract bool
}

// Checksum 返回迁移单元的稳定 SHA-256 校验和。
func (m Migration) Checksum() string {
	h := sha256.New()
	fmt.Fprintf(h, "v=%d\nname=%s\n", m.Version, m.Name)
	for _, stmt := range m.UpStatements {
		h.Write([]byte(strings.TrimSpace(stmt)))
		h.Write([]byte("\n;\n"))
	}
	if m.UpFunc != nil {
		h.Write([]byte("up_func=present\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Validate 对迁移定义执行安全与合法性检查（禁止 DROP TABLE 与清空 sql_mode）。
func (m Migration) Validate() error {
	if m.Version <= 0 {
		return fmt.Errorf("迁移版本号必须大于 0: %d", m.Version)
	}
	if strings.TrimSpace(m.Name) == "" {
		return fmt.Errorf("迁移 v%d 名称不能为空", m.Version)
	}
	if len(m.UpStatements) == 0 && m.UpFunc == nil {
		return fmt.Errorf("迁移 v%d (%s) 必须提供 UpStatements 或 UpFunc", m.Version, m.Name)
	}
	for _, stmt := range m.UpStatements {
		if reClearSQLMod.MatchString(stmt) {
			return fmt.Errorf("%w: v%d (%s) 禁止清空 sql_mode", ErrDestructiveDDLBlocked, m.Version, m.Name)
		}
		if !m.AllowDestructiveContract && reDropTable.MatchString(stmt) {
			return fmt.Errorf("%w: v%d (%s) 禁止执行 DROP TABLE", ErrDestructiveDDLBlocked, m.Version, m.Name)
		}
	}
	return nil
}

// AppliedMigration 表示 schema_migrations 表中的已执行记录。
type AppliedMigration struct {
	Version    int
	Name       string
	Checksum   string
	AppliedAt  time.Time
	DurationMS int64
}

// MigrationReport 汇总一次迁移执行的统计结果。
type MigrationReport struct {
	Applied []int
	Skipped []int
}

// MigrationRunner 管理版本化迁移表的初始化、分布式加锁与幂等执行。
type MigrationRunner struct {
	Dialect            Dialect
	LockName           string
	LockTimeoutSeconds int
	migrations         []Migration
}

// NewMigrationRunner 构造迁移执行器，默认采用 MySQL 方言。
func NewMigrationRunner(migrations ...Migration) (*MigrationRunner, error) {
	r := &MigrationRunner{
		Dialect:            DialectMySQL,
		LockName:           DefaultMigrationLockName,
		LockTimeoutSeconds: DefaultMigrationLockTimeoutSeconds,
	}
	if err := r.Register(migrations...); err != nil {
		return nil, err
	}
	return r, nil
}

// Register 注册一个或多个迁移并校验版本号唯一性与安全约束。
func (r *MigrationRunner) Register(migrations ...Migration) error {
	seen := make(map[int]string, len(r.migrations)+len(migrations))
	for _, existing := range r.migrations {
		seen[existing.Version] = existing.Name
	}
	for _, m := range migrations {
		if err := m.Validate(); err != nil {
			return err
		}
		if prev, dup := seen[m.Version]; dup {
			return fmt.Errorf("重复的迁移版本号 v%d: %s 与 %s", m.Version, prev, m.Name)
		}
		seen[m.Version] = m.Name
		r.migrations = append(r.migrations, m)
	}
	sort.Slice(r.migrations, func(i, j int) bool {
		return r.migrations[i].Version < r.migrations[j].Version
	})
	return nil
}

// Apply 获取分布式锁、创建 schema_migrations 表并按版本号顺序幂等执行未应用的迁移。
func (r *MigrationRunner) Apply(ctx context.Context, db *sql.DB) (*MigrationReport, error) {
	if db == nil {
		return nil, errors.New("数据库连接池不能为空")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("获取迁移数据库连接失败: %w", err)
	}
	defer conn.Close() //nolint:errcheck // 归还池连接

	release, err := r.acquireLock(ctx, conn)
	if err != nil {
		return nil, err
	}
	defer release()

	if err := r.ensureStrictMode(ctx, conn); err != nil {
		return nil, err
	}
	if err := r.ensureMigrationsTable(ctx, conn); err != nil {
		return nil, err
	}

	applied, err := r.loadApplied(ctx, conn)
	if err != nil {
		return nil, err
	}

	report := &MigrationReport{}
	for _, m := range r.migrations {
		wantSum := m.Checksum()
		if rec, ok := applied[m.Version]; ok {
			if rec.Checksum != wantSum {
				return report, fmt.Errorf("%w: v%d (%s) 已记录=%s 当前=%s",
					ErrChecksumMismatch, m.Version, m.Name, rec.Checksum, wantSum)
			}
			report.Skipped = append(report.Skipped, m.Version)
			continue
		}

		start := time.Now()
		for idx, stmt := range m.UpStatements {
			trimmed := strings.TrimSpace(stmt)
			if trimmed == "" {
				continue
			}
			if _, err := conn.ExecContext(ctx, trimmed); err != nil {
				return report, fmt.Errorf("执行迁移 v%d (%s) 语句 #%d 失败: %w", m.Version, m.Name, idx+1, err)
			}
		}
		if m.UpFunc != nil {
			if err := m.UpFunc(ctx, conn); err != nil {
				return report, fmt.Errorf("执行迁移 v%d (%s) UpFunc 失败: %w", m.Version, m.Name, err)
			}
		}

		durMS := time.Since(start).Milliseconds()
		if err := r.recordApplied(ctx, conn, m.Version, m.Name, wantSum, durMS); err != nil {
			return report, fmt.Errorf("记录迁移 v%d (%s) 状态失败: %w", m.Version, m.Name, err)
		}
		report.Applied = append(report.Applied, m.Version)
		slog.Info("数据库版本化迁移完成",
			"version", m.Version,
			"name", m.Name,
			"duration_ms", durMS,
		)
	}
	return report, nil
}

func (r *MigrationRunner) acquireLock(ctx context.Context, conn *sql.Conn) (func(), error) {
	if r.Dialect != DialectMySQL {
		return func() {}, nil
	}
	lockName := r.LockName
	if lockName == "" {
		lockName = DefaultMigrationLockName
	}
	timeout := r.LockTimeoutSeconds
	if timeout <= 0 {
		timeout = DefaultMigrationLockTimeoutSeconds
	}
	var locked sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT GET_LOCK(?, ?)`, lockName, timeout).Scan(&locked); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMigrationLockFailed, err)
	}
	if !locked.Valid || locked.Int64 != 1 {
		return nil, fmt.Errorf("%w: 锁 %q 已被其他实例占用", ErrMigrationLockFailed, lockName)
	}
	return func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(releaseCtx, `SELECT RELEASE_LOCK(?)`, lockName)
	}, nil
}

func (r *MigrationRunner) ensureStrictMode(ctx context.Context, conn *sql.Conn) error {
	if r.Dialect != DialectMySQL {
		return nil
	}
	var mode sql.NullString
	if err := conn.QueryRowContext(ctx, `SELECT @@SESSION.sql_mode`).Scan(&mode); err != nil {
		return fmt.Errorf("检查 MySQL sql_mode 失败: %w", err)
	}
	upper := strings.ToUpper(mode.String)
	if strings.Contains(upper, "STRICT_TRANS_TABLES") || strings.Contains(upper, "STRICT_ALL_TABLES") {
		return nil
	}
	// 该 SET 只作用于迁移专用的单条连接，且值取自同一服务器刚返回的 sql_mode 或固定常量，
	// 不含任何外部输入；校验字符集后以内联字面量下发，避免依赖预编译语句对系统变量赋值的方言差异。
	next := "STRICT_TRANS_TABLES"
	if strings.TrimSpace(mode.String) != "" {
		next = mode.String + ",STRICT_TRANS_TABLES"
	}
	if !reSQLModeValue.MatchString(next) {
		return fmt.Errorf("MySQL sql_mode 含无法安全下发的字符，拒绝启用严格模式: %q", mode.String)
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("SET SESSION sql_mode = '%s'", next)); err != nil {
		return fmt.Errorf("启用 MySQL 严格模式失败: %w", err)
	}
	return nil
}

func (r *MigrationRunner) ensureMigrationsTable(ctx context.Context, conn *sql.Conn) error {
	ddl := `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INT PRIMARY KEY,
		name VARCHAR(191) NOT NULL,
		checksum CHAR(64) NOT NULL,
		applied_at DATETIME(6) NOT NULL,
		duration_ms BIGINT NOT NULL DEFAULT 0
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`
	if r.Dialect == DialectSQLite {
		ddl = `CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			checksum TEXT NOT NULL,
			applied_at TEXT NOT NULL,
			duration_ms INTEGER NOT NULL DEFAULT 0
		)`
	}
	_, err := conn.ExecContext(ctx, ddl)
	return err
}

func (r *MigrationRunner) loadApplied(ctx context.Context, conn *sql.Conn) (map[int]AppliedMigration, error) {
	rows, err := conn.QueryContext(ctx, `SELECT version, name, checksum, duration_ms FROM schema_migrations ORDER BY version ASC`)
	if err != nil {
		return nil, fmt.Errorf("读取 schema_migrations 失败: %w", err)
	}
	defer rows.Close()

	out := make(map[int]AppliedMigration)
	for rows.Next() {
		var rec AppliedMigration
		if err := rows.Scan(&rec.Version, &rec.Name, &rec.Checksum, &rec.DurationMS); err != nil {
			return nil, err
		}
		out[rec.Version] = rec
	}
	return out, rows.Err()
}

func (r *MigrationRunner) recordApplied(ctx context.Context, conn *sql.Conn, version int, name, checksum string, durationMS int64) error {
	now := time.Now().UTC().Format("2006-01-02 15:04:05.000000")
	_, err := conn.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, name, checksum, applied_at, duration_ms) VALUES (?, ?, ?, ?, ?)`,
		version, name, checksum, now, durationMS,
	)
	return err
}

// ColumnExists 检查 MySQL 当前库中某表是否已包含指定列（用于幂等 Expand 迁移）。
func ColumnExists(ctx context.Context, conn *sql.Conn, table, column string) (bool, error) {
	var count int
	err := conn.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?
	`, table, column).Scan(&count)
	return count > 0, err
}

// TableExists 检查 MySQL 当前库中是否存在指定表。
func TableExists(ctx context.Context, conn *sql.Conn, table string) (bool, error) {
	var count int
	err := conn.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLES
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?
	`, table).Scan(&count)
	return count > 0, err
}

// IndexExists 检查 MySQL 当前库中某表是否已存在指定索引名。
func IndexExists(ctx context.Context, conn *sql.Conn, table, indexName string) (bool, error) {
	var count int
	err := conn.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM INFORMATION_SCHEMA.STATISTICS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ?
	`, table, indexName).Scan(&count)
	return count > 0, err
}

// EnsureColumn 若表存在且列不存在，则幂等执行 ADD COLUMN。
// 多实例同时收敛时，另一个实例可能已抢先补列：该「列已存在」错误视为成功。
func EnsureColumn(ctx context.Context, conn *sql.Conn, table, column, columnDef string) error {
	exists, err := TableExists(ctx, conn, table)
	if err != nil || !exists {
		return err
	}
	hasCol, err := ColumnExists(ctx, conn, table, column)
	if err != nil || hasCol {
		return err
	}
	stmt := fmt.Sprintf("ALTER TABLE `%s` ADD COLUMN `%s` %s", table, column, columnDef)
	if _, err := conn.ExecContext(ctx, stmt); err != nil {
		if isDuplicateDDLError(err) {
			return nil
		}
		return err
	}
	return nil
}

// EnsureIndex 若表存在且索引不存在，则幂等执行 ADD [UNIQUE] INDEX。
// 多实例同时收敛时，另一个实例可能已抢先建索引：该「索引已存在」错误视为成功。
func EnsureIndex(ctx context.Context, conn *sql.Conn, table, indexName string, unique bool, columnsExpr string) error {
	exists, err := TableExists(ctx, conn, table)
	if err != nil || !exists {
		return err
	}
	hasIdx, err := IndexExists(ctx, conn, table, indexName)
	if err != nil || hasIdx {
		return err
	}
	kind := "INDEX"
	if unique {
		kind = "UNIQUE INDEX"
	}
	stmt := fmt.Sprintf("ALTER TABLE `%s` ADD %s `%s` (%s)", table, kind, indexName, columnsExpr)
	if _, err := conn.ExecContext(ctx, stmt); err != nil {
		if isDuplicateDDLError(err) {
			return nil
		}
		return err
	}
	return nil
}

const (
	mysqlDuplicateColumn = 1060 // ER_DUP_FIELDNAME
	mysqlDuplicateKey    = 1061 // ER_DUP_KEYNAME
)

// isDuplicateDDLError 判断错误是否为「列/索引已存在」：并发扩列时属于幂等成功，而非迁移失败。
func isDuplicateDDLError(err error) bool {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == mysqlDuplicateColumn || mysqlErr.Number == mysqlDuplicateKey
	}
	return false
}
