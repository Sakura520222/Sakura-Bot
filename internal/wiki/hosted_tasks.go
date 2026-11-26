// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package wiki

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type OriginalTask struct {
	ID       string `json:"id,omitempty"`
	State    string `json:"state"`
	Restored int    `json:"restored"`
}
type originalWork struct {
	id, kind, cid, subject, actor, lease string
	recipient                            int64
}

const originalTenant = tenant.DefaultTenantID

func enqueueOriginal(ctx context.Context, tx *sql.Tx, kind, cid, subject, actor string, recipient int64) (string, error) {
	key := kind + ":" + cid + ":" + subject + ":" + strconv.FormatInt(recipient, 10)
	id := NewID()
	_, e := tx.ExecContext(ctx, `INSERT INTO original_wiki_web_tasks(id,tenant_id,kind,channel_id,subject_id,actor_id,recipient,active_key) VALUES(?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE id=original_wiki_web_tasks.id`, id, originalTenant, kind, cid, subject, actor, recipient, key)
	if e != nil {
		return "", e
	}
	e = tx.QueryRowContext(ctx, `SELECT id FROM original_wiki_web_tasks WHERE tenant_id=? AND active_key=?`, originalTenant, key).Scan(&id)
	return id, e
}
func (r *Runtime) QueueRepair(ctx context.Context, cid, actor string) (OriginalTask, error) {
	if !r.IsHostedHTTP() || !r.originalChannel(ctx, cid) {
		return OriginalTask{}, ErrOriginalTaskUnavailable
	}
	var id string
	e := r.Store.WithTx(ctx, func(tx *sql.Tx) error {
		var e error
		id, e = enqueueOriginal(ctx, tx, "repair", cid, "", actor, 0)
		return e
	})
	return OriginalTask{ID: id, State: "queued"}, e
}
func (r *Runtime) RepairStatus(ctx context.Context, cid string) (OriginalTask, error) {
	var v OriginalTask
	var b []byte
	e := r.Store.DB.QueryRowContext(ctx, `SELECT id,state,result_json FROM original_wiki_web_tasks WHERE tenant_id=? AND channel_id=? AND kind='repair' ORDER BY created_at DESC,id DESC LIMIT 1`, originalTenant, cid).Scan(&v.ID, &v.State, &b)
	if errors.Is(e, sql.ErrNoRows) {
		return OriginalTask{State: "none"}, nil
	}
	if e == nil && len(b) > 0 {
		var out struct {
			Restored int `json:"restored"`
		}
		e = json.Unmarshal(b, &out)
		v.Restored = out.Restored
	}
	return v, e
}
func (r *Runtime) repairOwner(ctx context.Context, actor string) bool {
	var ok bool
	e := r.Store.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM platform_users u JOIN tenant_members m ON m.user_id=u.id JOIN tenants t ON t.id=m.tenant_id
 WHERE m.tenant_id=? AND u.id=? AND u.status='active' AND m.status='active' AND t.status='active' AND u.is_platform_owner=TRUE AND m.role IN ('tenant_owner','tenant_admin'))`, originalTenant, actor).Scan(&ok)
	if e != nil || !ok {
		return false
	}
	tg, e := identity.NewService(database.NewPlatformDB(r.Store.DB), database.DialectMySQL).ConfiguredOwnerID(ctx, actor)
	if e != nil {
		return false
	}
	if tg == 0 {
		return true
	}
	if r.cfg == nil || r.cfg.Env == nil {
		return false
	}
	for _, v := range strings.Split(r.cfg.Env.Get("PLATFORM_OWNER_TELEGRAM_IDS"), ",") {
		if strings.TrimSpace(v) == strconv.FormatInt(tg, 10) {
			return true
		}
	}
	return false
}
func (r *Runtime) claimOriginal(ctx context.Context) (*originalWork, error) {
	var item *originalWork
	e := r.Store.WithTx(ctx, func(tx *sql.Tx) error {
		// A process can stop after sending a Telegram notification. Never repeat
		// an ambiguous send; the durable proposal remains visible to reviewers.
		if _, e := tx.ExecContext(ctx, `UPDATE original_wiki_web_tasks SET state='uncertain',active_key=NULL WHERE tenant_id=? AND state='sending' AND due_at<=UNIX_TIMESTAMP()`, originalTenant); e != nil {
			return e
		}
		var w originalWork
		e := tx.QueryRowContext(ctx, `SELECT id,kind,channel_id,subject_id,actor_id,recipient FROM original_wiki_web_tasks
   WHERE tenant_id=? AND state IN ('queued','running') AND due_at<=UNIX_TIMESTAMP() ORDER BY created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`, originalTenant).Scan(&w.id, &w.kind, &w.cid, &w.subject, &w.actor, &w.recipient)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		state := "running"
		if w.kind == "notify" {
			state = "sending"
		}
		w.lease = NewID()
		_, e = tx.ExecContext(ctx, `UPDATE original_wiki_web_tasks SET state=?,lease_id=?,due_at=UNIX_TIMESTAMP()+600 WHERE tenant_id=? AND id=?`, state, w.lease, originalTenant, w.id)
		item = &w
		return e
	})
	return item, e
}
func (r *Runtime) completeOriginal(ctx context.Context, w *originalWork, state string, result any) error {
	b, e := json.Marshal(result)
	if e != nil {
		return e
	}
	if state == "queued" {
		_, e = r.Store.DB.ExecContext(ctx, `UPDATE original_wiki_web_tasks SET state='queued',lease_id='',due_at=UNIX_TIMESTAMP()+15 WHERE tenant_id=? AND id=? AND lease_id=?`, originalTenant, w.id, w.lease)
		return e
	}
	_, e = r.Store.DB.ExecContext(ctx, `UPDATE original_wiki_web_tasks SET state=?,result_json=?,active_key=NULL,lease_id='' WHERE tenant_id=? AND id=? AND lease_id=?`, state, b, originalTenant, w.id, w.lease)
	return e
}

// RunHostedWebTasks belongs to the original runtime's lease holder. Each work
// item has an independent DB claim; the Web replicas never use Telegram RPC.
func (r *Runtime) RunHostedWebTasks(ctx context.Context) error {
	var nextPrune time.Time
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return nil
		}
		if r.Ready() {
			if !time.Now().Before(nextPrune) {
				nextPrune = time.Now().Add(time.Hour)
				_, e := r.Store.DB.ExecContext(ctx, `DELETE FROM original_wiki_web_tasks WHERE tenant_id=? AND state IN ('done','failed','uncertain','ineligible') AND updated_at<UTC_TIMESTAMP()-INTERVAL 90 DAY LIMIT 2000`, originalTenant)
				if e != nil && ctx.Err() == nil {
					r.logger.Warn("清理旧 Wiki 工单失败", "error", e)
				}
			}
			worked, e := r.RunHostedWebTask(ctx)
			if e != nil && ctx.Err() == nil {
				r.logger.Warn("旧 Wiki 后台工单暂不可用", "error", e)
			}
			if worked && e == nil {
				continue
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
func (r *Runtime) RunHostedWebTask(ctx context.Context) (bool, error) {
	w, e := r.claimOriginal(ctx)
	if e != nil || w == nil {
		return false, e
	}
	work, stop := context.WithTimeout(ctx, 8*time.Minute)
	defer stop()
	state := "done"
	var result any
	switch {
	case !r.originalChannel(work, w.cid):
		state = "ineligible"
	case w.kind == "notify":
		if r.cfg == nil || !slices.Contains(r.cfg.AdminIDs(), w.recipient) {
			state = "ineligible"
			break
		}
		if bot := r.bot(); bot == nil || !bot.IsConnected() {
			state = "queued"
			break
		}
		if e = r.sendOriginalProposal(work, w.subject, w.recipient); e != nil {
			state = "uncertain"
		}
	case w.kind == "repair":
		if !r.repairOwner(work, w.actor) {
			state = "ineligible"
			break
		}
		if client := r.userBot(); client == nil || !client.IsConnected() {
			state = "queued"
			break
		}
		var c *ChannelRecord
		c, e = r.Store.GetChannel(work, w.cid)
		if e != nil || c == nil {
			state = "failed"
			break
		}
		var ids []int64
		ids, e = r.RepairOriginalExclusions(work, c, w.actor, w.id)
		if e != nil {
			state = "failed"
			break
		}
		result = map[string]int{"restored": len(ids)}
	case w.kind == "avatar":
		state, e = r.refreshOriginalAvatar(work, w.cid)
	default:
		e = fmt.Errorf("unknown original Wiki task kind")
		state = "failed"
	}
	if w.kind == "repair" && state != "queued" {
		var paused string
		if check := r.Store.DB.QueryRowContext(work, `SELECT paused_job FROM original_wiki_web_tasks WHERE tenant_id=? AND id=? AND lease_id=?`, originalTenant, w.id, w.lease).Scan(&paused); check != nil {
			state = "queued"
		} else if paused != "" {
			if cleanErr := r.releaseOriginalPause(work, w.cid, paused, w.id, "wiki-worker", w.id); cleanErr != nil {
				state = "queued"
				e = cleanErr
			}
		}
	}
	if work.Err() != nil && w.kind != "notify" {
		state = "queued"
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if finalErr := r.completeOriginal(finish, w, state, result); finalErr != nil {
		return true, finalErr
	}
	return true, e
}
