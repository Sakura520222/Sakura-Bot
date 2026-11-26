package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/contracts"
	"github.com/go-sql-driver/mysql"
)

func (m *Manager) ReserveMessage(ctx context.Context, id string, user int64, limits contracts.QuotaLimits, admin bool) (contracts.QuotaCheckResult, error) {
	return m.ReserveMessageOnDay(ctx, id, user, limits, admin, QuotaDate(time.Now()))
}
func (m *Manager) ReserveMessageOnDay(ctx context.Context, id string, user int64, limits contracts.QuotaLimits, admin bool, date string, turnIDs ...string) (out contracts.QuotaCheckResult, e error) {
	var turn string
	if len(turnIDs) > 0 {
		turn = turnIDs[0]
	}
	if !validQAKey(id) || strings.HasPrefix(strings.ToLower(id), "free-api:") || user == 0 || !validQADay(date) || len(turn) > 100 || len(turnIDs) > 1 {
		return out, errors.New("invalid QA reservation")
	}
	admin = admin && user > 0
	e = m.qaWrite(ctx, true, func(q qaTx) error {
		out = contracts.QuotaCheckResult{}
		t := q.table(qaReservations)
		owner := m.qaOwner.Load()
		if owner != nil {
			var alive bool
			if err := q.row("SELECT IS_USED_LOCK(CONCAT('qa38:',?)) IS NOT NULL", *owner).Scan(&alive); err != nil {
				return err
			}
			if !alive {
				return errors.New("QA runtime liveness connection lost")
			}
		}
		// Acquire the message identity before any allowance or points. A failed
		// admission rolls this row back; a retried committed or refunded ID is final.
		e := q.exec("INSERT INTO "+t+"("+qaColumns+",id,user_id,query_date,source,state,units,turn_id) VALUES(?,?,?,?,?,'admin','reserved',0,?)", q.args(id, user, date, turn)...)
		var me *mysql.MySQLError
		if errors.As(e, &me) && me.Number == 1062 {
			out.Message = "这条消息已经处理或接纳，请勿重复提交。"
			return errQADenied
		}
		if e != nil {
			return e
		}
		source := "admin"
		var units, used int64
		remaining := int64(-1)
		if !admin {
			total, e := q.dayCount(date)
			if e != nil {
				return e
			}
			if total >= limits.TotalDaily {
				out.Message = "今日全站额度已用尽，积分不能绕过全站上限。"
				return errQADenied
			}
			if e = q.actor(user); e != nil {
				return e
			}
			used, _, e = q.usage(user, date)
			if e != nil {
				return e
			}
			if used >= limits.UserDaily {
				if user < 0 {
					out.Used = used
					out.Message = "本群匿名管理员的当日共享额度已用尽，请明日重试或使用真实账号提问。"
					return errQADenied
				}
				balance, e := q.points(user)
				if e != nil {
					return e
				}
				if balance < 10 {
					out.Message = "免费次数已用完且积分不足，可在已启用助手的评论区发送「签到」获取积分。"
					return errQADenied
				}
				units = 10
				source = "points"
				remaining = 0
				if e = q.adjustPoints(user, -units); e != nil {
					return e
				}
				if e = q.entry(id, user, -units, "message"); e != nil {
					return e
				}
			} else {
				if e = q.free(user, date); e != nil {
					return e
				}
				used++
				remaining = limits.UserDaily - used
				source = "free"
			}
			if e = q.change("UPDATE "+q.table(qaDays)+" SET messages=messages+1 WHERE "+qaWhere+" AND billing_day=?", q.args(date)...); e != nil {
				return e
			}
			if e = q.change("UPDATE "+t+" SET source=?,units=? WHERE "+qaWhere+" AND id=?", append([]any{source, units}, q.args(id)...)...); e != nil {
				return e
			}
		}
		if owner != nil {
			if e = q.exec("INSERT INTO qa_tenant_reservation_owners("+qaColumns+",id,owner_id) VALUES(?,?,?,?)", q.args(id, *owner)...); e != nil {
				return e
			}
		}
		out = contracts.QuotaCheckResult{Allowed: true, IsAdmin: admin, Used: used, Remaining: remaining}
		return nil
	})
	if e != nil {
		return contracts.QuotaCheckResult{}, e
	}
	return out, nil
}
func (q qaTx) entry(id string, user, delta int64, reason string) error {
	return q.exec("INSERT INTO "+q.table(qaLedger)+"("+qaColumns+",id,user_id,units,reason) VALUES(?,?,?,?,?,?)", q.args(id, user, delta, reason)...)
}
func (m *Manager) FinishReservation(ctx context.Context, id string, success bool) error {
	return m.FinishReservations(ctx, []string{id}, success)
}
func (m *Manager) FinishReservations(ctx context.Context, ids []string, success bool) error {
	return m.finishQA(ctx, ids, success, false, false)
}

type qaReservation struct {
	id, date, source, state string
	user, units             int64
}

func (m *Manager) finishQA(ctx context.Context, ids []string, success, recovery, ownedOnly bool) error {
	if len(ids) == 0 {
		return nil
	}
	ordered := slices.Clone(ids)
	sort.Strings(ordered)
	ordered = slices.Compact(ordered)
	return m.qaWrite(ctx, false, func(q qaTx) error {
		list := make([]qaReservation, 0, len(ordered))
		var days []string
		var users []int64
		for _, id := range ordered {
			if !validQAKey(id) {
				return errors.New("invalid reservation id")
			}
			r := qaReservation{id: id}
			e := q.row("SELECT id,user_id,CAST(query_date AS CHAR),source,state,units FROM "+q.table(qaReservations)+" WHERE "+qaWhere+" AND id=? FOR UPDATE", q.args(id)...).Scan(&r.id, &r.user, &r.date, &r.source, &r.state, &r.units)
			if errors.Is(e, sql.ErrNoRows) && recovery {
				continue
			}
			if e != nil {
				return e
			}
			if r.state != "reserved" {
				continue
			}
			if recovery {
				var alive bool
				e = q.row("SELECT IS_USED_LOCK(CONCAT('qa38:',owner_id)) IS NOT NULL FROM qa_tenant_reservation_owners WHERE "+qaWhere+" AND id=? FOR UPDATE", q.args(id)...).Scan(&alive)
				if errors.Is(e, sql.ErrNoRows) {
					if ownedOnly {
						continue
					}
				} else if e != nil {
					return e
				} else if alive {
					continue
				}
			}
			list = append(list, r)
			if !success && r.source != "admin" {
				days = append(days, r.date)
				users = append(users, r.user)
			}
		}
		sort.Strings(days)
		slices.Sort(users)
		for _, d := range slices.Compact(days) {
			if _, e := q.dayCount(d); e != nil {
				return e
			}
		}
		for _, u := range slices.Compact(users) {
			if e := q.actor(u); e != nil {
				return e
			}
		}
		for _, r := range list {
			next := "completed"
			if !success {
				next = "refunded"
				if r.source != "admin" {
					if e := q.change("UPDATE "+q.table(qaDays)+" SET messages=messages-1 WHERE "+qaWhere+" AND billing_day=? AND messages>0", q.args(r.date)...); e != nil {
						return e
					}
				}
				switch r.source {
				case "points":
					if r.units == 0 {
						r.units = 10
					} // earliest legacy rows predate the units column.
					if r.units < 0 || r.user <= 0 {
						return errors.New("invalid reserved points")
					}
					if e := q.adjustPoints(r.user, r.units); e != nil {
						return e
					}
					if e := q.entry("refund:"+r.id, r.user, r.units, "refund"); e != nil {
						return e
					}
				case "free":
					if e := q.change("UPDATE "+q.table(qaUsage)+" SET usage_count=usage_count-1 WHERE "+qaWhere+" AND user_id=? AND query_date=? AND usage_count>0", q.args(r.user, r.date)...); e != nil {
						return e
					}
				case "admin":
				default:
					return errors.New("unknown reservation source")
				}
			}
			if e := q.change("UPDATE "+q.table(qaReservations)+" SET state=? WHERE "+qaWhere+" AND id=? AND state='reserved'", append([]any{next}, q.args(r.id)...)...); e != nil {
				return e
			}
			if e := q.exec("DELETE FROM qa_tenant_reservation_owners WHERE "+qaWhere+" AND id=?", q.args(r.id)...); e != nil {
				return e
			}
		}
		return nil
	})
}
func (m *Manager) Checkin(ctx context.Context, user int64, day string) (units int64, added bool, err error) {
	if user <= 0 || !validQADay(day) {
		return 0, false, errors.New("invalid check-in actor or date")
	}
	err = m.qaWrite(ctx, true, func(q qaTx) error {
		added = false
		if e := q.actor(user); e != nil {
			return e
		}
		e := q.row("SELECT units FROM "+q.table(qaCheckins)+" WHERE "+qaWhere+" AND user_id=? AND billing_day=?", q.args(user, day)...).Scan(&units)
		if e == nil {
			return nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		n, e := rand.Int(rand.Reader, big.NewInt(50))
		if e != nil {
			return e
		}
		units = n.Int64() + 1
		if e = q.exec("INSERT INTO "+q.table(qaCheckins)+"("+qaColumns+",user_id,billing_day,units) VALUES(?,?,?,?,?)", q.args(user, day, units)...); e != nil {
			return e
		}
		if e = q.adjustPoints(user, units); e != nil {
			return e
		}
		if e = q.entry(fmt.Sprintf("checkin:%d:%s", user, day), user, units, "checkin"); e != nil {
			return e
		}
		added = true
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return
}
func (m *Manager) Points(ctx context.Context, user int64) (n int64, e error) {
	e = m.qaRead(ctx, func(q qaTx) error { var x error; n, x = q.points(user); return x })
	return
}
func (m *Manager) BillingUsage(ctx context.Context, user int64, day string) (used, total int64, e error) {
	e = m.qaRead(ctx, func(q qaTx) error {
		if e := q.row("SELECT COUNT(*) FROM "+q.table(qaReservations)+" WHERE "+qaWhere+" AND user_id=? AND query_date=? AND state<>'refunded'", q.args(user, day)...).Scan(&used); e != nil {
			return e
		}
		return q.currentTotal(day, &total)
	})
	return
}
func (q qaTx) currentTotal(day string, n *int64) error {
	e := q.row("SELECT messages FROM "+q.table(qaDays)+" WHERE "+qaWhere+" AND billing_day=?", q.args(day)...).Scan(n)
	if errors.Is(e, sql.ErrNoRows) {
		return q.row("SELECT COALESCE(SUM(usage_count),0) FROM "+q.table(qaUsage)+" WHERE "+qaWhere+" AND query_date=?", q.args(day)...).Scan(n)
	}
	return e
}

type BillingSnapshot struct {
	PointUnits int64 `json:"point_units"`
	FreeUsed   int64 `json:"free_used"`
	SiteUsed   int64 `json:"site_used"`
	CheckedIn  bool  `json:"checked_in"`
}

func (m *Manager) BillingSnapshot(ctx context.Context, user int64, day string) (out BillingSnapshot, e error) {
	e = m.qaRead(ctx, func(q qaTx) error {
		var e error
		if out.PointUnits, e = q.points(user); e != nil {
			return e
		}
		if out.FreeUsed, _, e = q.usage(user, day); e != nil {
			return e
		}
		if e = q.currentTotal(day, &out.SiteUsed); e != nil {
			return e
		}
		return q.row("SELECT EXISTS(SELECT 1 FROM "+q.table(qaCheckins)+" WHERE "+qaWhere+" AND user_id=? AND billing_day=?)", q.args(user, day)...).Scan(&out.CheckedIn)
	})
	return
}
func (m *Manager) ReservationState(ctx context.Context, id string, user int64) (state string, e error) {
	e = m.qaRead(ctx, func(q qaTx) error {
		e := q.row("SELECT state FROM "+q.table(qaReservations)+" WHERE "+qaWhere+" AND id=? AND user_id=?", q.args(id, user)...).Scan(&state)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		return e
	})
	return
}
