package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/qaaccount"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// Each page is one short transaction. Existing rows are copied under shared
// locks before advancing their cursor. The installed triggers capture inserts,
// edits and deletes on either side of a cursor, including rollback binaries.
func (m *Manager) BackfillQABatch(ctx context.Context) (bool, error) {
	if s, e := qaScopeFrom(ctx); e != nil || !s.original() {
		return false, tenant.ErrCrossTenantAccess
	}
	for _, r := range qaaccount.Resources {
		tx, e := m.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if e != nil {
			return false, e
		}
		hadWork, e := copyQAChunk(ctx, tx, r)
		if e != nil {
			_ = tx.Rollback()
			return false, e
		}
		if e = tx.Commit(); e != nil {
			return false, e
		}
		if hadWork {
			return false, nil
		}
	}
	return true, nil
}
func copyQAChunk(ctx context.Context, tx *sql.Tx, r qaaccount.Resource) (bool, error) {
	args := []any{tenant.DefaultTenantID, tenant.DefaultCommunityID}
	pk := append(append([]any{}, args...), r.Legacy)
	_, e := tx.ExecContext(ctx, "INSERT INTO qa_tenant_backfill("+qaColumns+",resource,cursor_json,done) VALUES(?,?,?,'[]',FALSE) ON DUPLICATE KEY UPDATE resource=resource", pk...)
	if e != nil {
		return false, e
	}
	var raw string
	var done bool
	e = tx.QueryRowContext(ctx, "SELECT cursor_json,done FROM qa_tenant_backfill WHERE "+qaWhere+" AND resource=? FOR UPDATE", pk...).Scan(&raw, &done)
	if e != nil || done {
		return false, e
	}
	var last []string
	if e = json.Unmarshal([]byte(raw), &last); e != nil {
		return false, e
	}
	if len(last) != 0 && len(last) != len(r.Key) {
		return false, errors.New("invalid QA migration cursor")
	}
	projection := make([]string, 0, len(r.Key))
	marks := make([]string, 0, len(r.Key))
	for _, k := range r.Key {
		projection = append(projection, "CAST("+k+" AS CHAR)")
		p := "?"
		if k == "user_id" {
			p = "CAST(? AS SIGNED)"
		} else if k == "billing_day" {
			p = "CAST(? AS DATE)"
		}
		marks = append(marks, p)
	}
	keys := strings.Join(r.Key, ",")
	bound := "(" + keys + ")"
	values := "(" + strings.Join(marks, ",") + ")"
	where := qaWhere
	params := append([]any{}, args...)
	if len(last) > 0 {
		where += " AND " + bound + ">" + values
		for _, v := range last {
			params = append(params, v)
		}
	}
	rows, e := tx.QueryContext(ctx, "SELECT "+strings.Join(projection, ",")+" FROM "+r.Legacy+" WHERE "+where+" ORDER BY "+keys+" LIMIT 64 LOCK IN SHARE MODE", params...)
	if e != nil {
		return false, e
	}
	var end []string
	count := 0
	for rows.Next() {
		end = make([]string, len(r.Key))
		dest := make([]any, len(end))
		for i := range end {
			dest[i] = &end[i]
		}
		if e = rows.Scan(dest...); e != nil {
			rows.Close()
			return false, e
		}
		count++
	}
	if e = errors.Join(rows.Err(), rows.Close()); e != nil {
		return false, e
	}
	if count > 0 {
		cols := qaColumns + "," + strings.Join(r.Columns, ",")
		where += " AND " + bound + "<=" + values
		for _, v := range end {
			params = append(params, v)
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO "+r.Table+"("+cols+") SELECT "+cols+" FROM "+r.Legacy+" WHERE "+where+" ORDER BY "+keys+" ON DUPLICATE KEY UPDATE tenant_id="+r.Table+".tenant_id", params...)
		if e != nil {
			return false, e
		}
		data, _ := json.Marshal(end)
		raw = string(data)
	}
	_, e = tx.ExecContext(ctx, "UPDATE qa_tenant_backfill SET cursor_json=?,done=? WHERE "+qaWhere+" AND resource=?", append([]any{raw, count < 64}, pk...)...)
	return true, e
}
