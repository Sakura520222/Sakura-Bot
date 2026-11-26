// Package qaaccount describes the tenant-scoped QA quota and points storage.
package qaaccount

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/go-sql-driver/mysql"
)

type Resource struct {
	Legacy, Table   string
	Columns, Key    []string
	Fields, Indexes string
}

var Resources = []Resource{
	{"usage_quota", "qa_tenant_usage", []string{"user_id", "query_date", "usage_count", "last_reset"}, []string{"user_id", "query_date"}, "user_id BIGINT NOT NULL,query_date VARCHAR(10) NOT NULL,usage_count INT DEFAULT 0,last_reset DATETIME DEFAULT CURRENT_TIMESTAMP", ",KEY qa_tusage_day(tenant_id,community_id,query_date)"},
	{"qa_daily_total", "qa_tenant_days", []string{"billing_day", "messages"}, []string{"billing_day"}, "billing_day DATE NOT NULL,messages BIGINT NOT NULL DEFAULT 0", ""},
	{"qa_points", "qa_tenant_points", []string{"user_id", "units"}, []string{"user_id"}, "user_id BIGINT NOT NULL,units BIGINT NOT NULL DEFAULT 0", ""},
	{"qa_checkins", "qa_tenant_checkins", []string{"user_id", "billing_day", "units"}, []string{"user_id", "billing_day"}, "user_id BIGINT NOT NULL,billing_day DATE NOT NULL,units INT NOT NULL", ""},
	{"qa_points_ledger", "qa_tenant_points_ledger", []string{"id", "user_id", "units", "reason", "created_at"}, []string{"id", "reason"}, "id VARCHAR(120) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,user_id BIGINT NOT NULL,units BIGINT NOT NULL,reason VARCHAR(32) NOT NULL,created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP", ",KEY qa_tledger_user(tenant_id,community_id,user_id)"},
	{"qa_message_reservations", "qa_tenant_reservations", []string{"id", "user_id", "query_date", "source", "state", "units", "turn_id", "created_at"}, []string{"id"}, "id VARCHAR(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,user_id BIGINT NOT NULL,query_date DATE NOT NULL,source VARCHAR(16) NOT NULL,state VARCHAR(16) NOT NULL,units INT NOT NULL DEFAULT 0,turn_id VARCHAR(100) NOT NULL DEFAULT '',created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP", ",KEY qa_tres_state(tenant_id,community_id,state,id),KEY qa_tres_usage(tenant_id,community_id,user_id,query_date,state)"},
}

const Scope = "tenant_id,community_id"
const Predicate = "tenant_id=? AND community_id=?"
const cols = "tenant_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL, community_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,"
const suffix = ") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci"

func Statements() []string {
	var out []string
	for _, r := range Resources {
		out = append(out, "CREATE TABLE IF NOT EXISTS "+r.Table+" ("+cols+r.Fields+",PRIMARY KEY("+Scope+","+strings.Join(r.Key, ",")+")"+r.Indexes+suffix)
	}
	return append(out,
		"CREATE TABLE IF NOT EXISTS qa_tenant_actor_locks ("+cols+"user_id BIGINT NOT NULL,PRIMARY KEY("+Scope+",user_id)"+suffix,
		"CREATE TABLE IF NOT EXISTS qa_tenant_reservation_owners ("+cols+"id VARCHAR(100) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,owner_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,PRIMARY KEY("+Scope+",id),KEY qa_towners(owner_id,tenant_id,community_id),FOREIGN KEY(tenant_id,community_id,id) REFERENCES qa_tenant_reservations(tenant_id,community_id,id) ON DELETE CASCADE"+suffix,
		"CREATE TABLE IF NOT EXISTS qa_tenant_backfill ("+cols+"resource VARCHAR(48) NOT NULL,cursor_json TEXT NOT NULL,done BOOLEAN NOT NULL,PRIMARY KEY("+Scope+",resource)"+suffix)
}
func active(alias string) string {
	return alias + ".tenant_id='" + tenant.DefaultTenantID + "' AND " + alias + ".community_id='" + tenant.DefaultCommunityID + "'"
}
func oldMatch(r Resource) string {
	preds := []string{"tenant_id=OLD.tenant_id", "community_id=OLD.community_id"}
	for _, k := range r.Key {
		preds = append(preds, k+"=OLD."+k)
	}
	return strings.Join(preds, " AND ")
}

type bridgeTrigger struct{ name, table, event, body string }

func (t bridgeTrigger) createSQL() string {
	return fmt.Sprintf("CREATE TRIGGER IF NOT EXISTS %s AFTER %s ON %s FOR EACH ROW %s", t.name, t.event, t.table, t.body)
}

func triggers(r Resource, idx int) []bridgeTrigger {
	all := append([]string{"tenant_id", "community_id"}, r.Columns...)
	vals := make([]string, 0, len(all))
	set := make([]string, 0, len(all))
	for _, c := range all {
		vals = append(vals, "NEW."+c)
		set = append(set, c+"=NEW."+c)
	}
	ins := "IF " + active("NEW") + " THEN INSERT INTO " + r.Table + " (" + strings.Join(all, ",") + ") VALUES (" + strings.Join(vals, ",") + ") ON DUPLICATE KEY UPDATE " + strings.Join(set, ",") + "; END IF;"
	del := "DELETE FROM " + r.Table + " WHERE " + oldMatch(r) + ";"
	unchanged := active("NEW")
	for _, c := range r.Key {
		unchanged += " AND NEW." + c + "=OLD." + c
	}
	makeTrigger := func(k, ev, body string) bridgeTrigger {
		return bridgeTrigger{name: fmt.Sprintf("qa38_%d_%s", idx, k), table: r.Legacy, event: ev, body: "BEGIN " + body + " END"}
	}
	return []bridgeTrigger{makeTrigger("i", "INSERT", ins), makeTrigger("u", "UPDATE", "IF "+active("OLD")+" AND NOT ("+unchanged+") THEN "+del+" END IF; "+ins), makeTrigger("d", "DELETE", "IF "+active("OLD")+" THEN "+del+" END IF;")}
}

// The generated actions contain only identifiers, fixed single-quoted tenant
// IDs and ordinary SQL operators. Ignore formatting outside literals while
// retaining statement order, identifier case and every scope predicate.
var triggerToken = regexp.MustCompile("'[^']*'|`[^`]*`|[[:alnum:]_]+|[^[:space:]]")

func sameTriggerAction(actual, want string) bool {
	got := triggerToken.FindAllString(strings.TrimSuffix(strings.TrimSpace(actual), ";"), -1)
	expected := triggerToken.FindAllString(want, -1)
	if len(got) != len(expected) {
		return false
	}
	for i, v := range expected {
		if got[i] == v {
			continue
		}
		if v[0] >= 'A' && v[0] <= 'Z' && strings.EqualFold(v, got[i]) {
			continue
		}
		if v[0] >= 'a' && v[0] <= 'z' && got[i] == "`"+v+"`" {
			continue
		}
		return false
	}
	return true
}
func (t bridgeTrigger) installed(ctx context.Context, c *sql.Conn) (bool, error) {
	var sameSchema bool
	var table, timing, event, orientation, body string
	e := c.QueryRowContext(ctx, `SELECT CAST(EVENT_OBJECT_SCHEMA AS BINARY)=CAST(DATABASE() AS BINARY),EVENT_OBJECT_TABLE,ACTION_TIMING,EVENT_MANIPULATION,ACTION_ORIENTATION,ACTION_STATEMENT
		FROM INFORMATION_SCHEMA.TRIGGERS WHERE CAST(TRIGGER_SCHEMA AS BINARY)=CAST(DATABASE() AS BINARY) AND TRIGGER_NAME=?`, t.name).Scan(&sameSchema, &table, &timing, &event, &orientation, &body)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, fmt.Errorf("读取 V38 QA 触发器 %s 元数据失败: %w", t.name, e)
	}
	if !sameSchema || table != t.table || timing != "AFTER" || event != t.event || orientation != "ROW" || !sameTriggerAction(body, t.body) {
		return false, fmt.Errorf("V38 QA 触发器 %s 与版本定义不符，请 DBA 核对当前数据库中 %s 的 AFTER %s FOR EACH ROW 及完整双写语句", t.name, t.table, t.event)
	}
	return true, nil
}
func (t bridgeTrigger) ensure(ctx context.Context, c *sql.Conn) error {
	exists, e := t.installed(ctx, c)
	if e != nil || exists {
		return e
	}
	_, createErr := c.ExecContext(ctx, t.createSQL())
	// Another replica or a DBA may have installed a trigger between the
	// metadata read and CREATE. Verify its actual definition in either case.
	exists, e = t.installed(ctx, c)
	if e != nil || exists {
		return e
	}
	if createErr == nil {
		return fmt.Errorf("无法验证已创建的 V38 QA 触发器 %s，请 DBA 检查应用对 %s 的 TRIGGER 元数据可见权限", t.name, t.table)
	}
	var m *mysql.MySQLError
	if errors.As(createErr, &m) && (m.Number == 1419 || m.Number == 1142 || m.Number == 1227 || m.Number == 1044) {
		return fmt.Errorf("V38 QA 触发器 %s 缺失或不可见，当前账号无法创建；请 DBA 在当前数据库为 %s 预装 V38 触发器并允许应用读取该表的 TRIGGER 元数据: %w", t.name, t.table, createErr)
	}
	return fmt.Errorf("创建 V38 QA 触发器 %s 失败: %w", t.name, createErr)
}
func ensureInstant(ctx context.Context, c *sql.Conn, table, col, definition string) error {
	ok, e := database.ColumnExists(ctx, c, table, col)
	if e != nil || ok {
		return e
	}
	_, e = c.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN "+col+" "+definition+", ALGORITHM=INSTANT")
	var m *mysql.MySQLError
	if errors.As(e, &m) && m.Number == 1060 {
		return nil
	}
	return e
}

// InstallBridge is also called by the independent QA binary after it creates
// the legacy tables. No startup statement copies data or rebuilds a primary key.
func InstallBridge(ctx context.Context, c *sql.Conn) error {
	for i, r := range Resources {
		exists, e := database.TableExists(ctx, c, r.Legacy)
		if e != nil {
			return e
		}
		if !exists {
			continue
		}
		if e = ensureInstant(ctx, c, r.Legacy, "tenant_id", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '"+tenant.DefaultTenantID+"'"); e != nil {
			return e
		}
		if e = ensureInstant(ctx, c, r.Legacy, "community_id", "CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '"+tenant.DefaultCommunityID+"'"); e != nil {
			return e
		}
		if r.Legacy == "qa_message_reservations" {
			for _, col := range []struct{ name, typ string }{{"units", "INT NOT NULL DEFAULT 0"}, {"turn_id", "VARCHAR(100) NOT NULL DEFAULT ''"}} {
				if e = ensureInstant(ctx, c, r.Legacy, col.name, col.typ); e != nil {
					return e
				}
			}
		}
		for _, t := range triggers(r, i) {
			if e = t.ensure(ctx, c); e != nil {
				return e
			}
		}
	}
	return nil
}
func Initialize(ctx context.Context, db *sql.DB) error {
	c, e := db.Conn(ctx)
	if e != nil {
		return e
	}
	defer c.Close()
	for _, q := range Statements() {
		if _, e = c.ExecContext(ctx, q); e != nil {
			return e
		}
	}
	return InstallBridge(ctx, c)
}
