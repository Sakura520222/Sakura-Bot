// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package wiki

import (
	"context"
	"database/sql"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"time"
)

func (r *Runtime) RepairOriginalExclusions(ctx context.Context, channel *ChannelRecord, actor, task string) (restored []int64, resultErr error) {
	marker := task
	if marker == "" {
		marker = NewID()
	}
	var active, paused string
	e := r.Store.WithTx(ctx, func(tx *sql.Tx) error {
		if task != "" {
			if e := tx.QueryRowContext(ctx, `SELECT paused_job FROM original_wiki_web_tasks WHERE tenant_id=? AND id=? FOR UPDATE`, tenant.DefaultTenantID, task).Scan(&paused); e != nil {
				return e
			}
		}
		var current sql.NullString
		if e := tx.QueryRowContext(ctx, "SELECT active_job FROM wiki_channels WHERE id=? FOR UPDATE", channel.ID).Scan(&current); e != nil {
			return e
		}
		active = current.String
		if paused != "" && active != paused {
			return errors.New("Wiki 任务已由其他操作更新")
		}
		if active == "" || active == paused {
			return nil
		}
		var status string
		e := tx.QueryRowContext(ctx, "SELECT status FROM wiki_jobs WHERE id=? AND channel_id=? FOR UPDATE", active, channel.ID).Scan(&status)
		if errors.Is(e, sql.ErrNoRows) {
			active = ""
			return nil
		}
		if e != nil {
			return e
		}
		if status != "running" && status != "pending" && status != "partial" {
			return nil
		}
		if e = r.Store.controlJobTx(ctx, tx, channel.ID, active, "pause", actor); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "UPDATE wiki_jobs SET progress=JSON_SET(COALESCE(progress,JSON_OBJECT()),'$.original_repair_pause',?) WHERE id=? AND channel_id=?", marker, active, channel.ID); e != nil {
			return e
		}
		paused = active
		if task != "" {
			_, e = tx.ExecContext(ctx, `UPDATE original_wiki_web_tasks SET paused_job=? WHERE tenant_id=? AND id=?`, paused, tenant.DefaultTenantID, task)
		}
		return e
	})
	if e != nil {
		return nil, e
	}
	if paused != "" {
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if e := r.releaseOriginalPause(cleanup, channel.ID, paused, marker, actor, task); e != nil {
				resultErr = errors.Join(resultErr, e)
			}
			r.Wake()
		}()
	}
	var err error
	restored, err = r.Collector.RepairExclusions(ctx, channel)
	if err != nil {
		return nil, err
	}
	if restored == nil {
		restored = []int64{}
	}
	err = r.Store.WithTx(ctx, func(tx *sql.Tx) error {
		var channelID string
		err := tx.QueryRowContext(ctx, "SELECT id FROM wiki_channels WHERE id=? FOR UPDATE", channel.ID).Scan(&channelID)
		if err != nil {
			return err
		}
		if len(restored) > 0 {
			if active != "" {
				var cursorRaw, progressRaw []byte
				query := "SELECT `cursor`,progress FROM wiki_jobs WHERE id=? AND channel_id=? FOR UPDATE"
				if err := tx.QueryRowContext(ctx, query, active, channel.ID).Scan(&cursorRaw, &progressRaw); err != nil {
					return err
				}
				cursor, progress := decodeMapJSON(cursorRaw), decodeMapJSON(progressRaw)
				if _, ok := cursor["batch_pipeline"]; ok {
					cursor["source_after"] = ""
					cursor["processed_count"] = 0
					delete(cursor, "page_after")
					cursor["revisions"] = map[string]any{}
					delete(cursor, "dropped_pages")
					progress["processed"] = 0
					progress["processed_chunks"] = 0
					progress["generation_complete"] = false
					progress["review_complete"] = false
					if _, err := tx.ExecContext(ctx, "UPDATE wiki_jobs SET phase='extract',`cursor`=?,progress=? WHERE id=?",
						EncodeJSON(cursor), EncodeJSON(progress), active); err != nil {
						return err
					}
				}
			} else if channel.Enabled {
				if _, err := r.Store.EnqueueJob(ctx, tx, channel.ID, "reindex", actor, "", false); err != nil {
					return err
				}
			}
		}
		return r.Store.Audit(ctx, tx, channel.ID, "repair_exclusions", channel.ID, actor, map[string]any{"restored_message_ids": restored})
	})
	r.Wake()
	return restored, err
}

func (r *Runtime) releaseOriginalPause(ctx context.Context, cid, paused, marker, actor, task string) error {
	return r.Store.WithTx(ctx, func(tx *sql.Tx) error {
		var id string
		if e := tx.QueryRowContext(ctx, "SELECT id FROM wiki_channels WHERE id=? FOR UPDATE", cid).Scan(&id); e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var status, owner string
		e := tx.QueryRowContext(ctx, "SELECT status,COALESCE(JSON_UNQUOTE(JSON_EXTRACT(progress,'$.original_repair_pause')),'') FROM wiki_jobs WHERE id=? AND channel_id=? FOR UPDATE", paused, cid).Scan(&status, &owner)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if status == "paused" && owner == marker {
			if e := r.Store.controlJobTx(ctx, tx, cid, paused, "resume", actor); e != nil {
				return e
			}
		}
		if task != "" {
			_, e := tx.ExecContext(ctx, `UPDATE original_wiki_web_tasks SET paused_job='' WHERE tenant_id=? AND id=? AND paused_job=?`, tenant.DefaultTenantID, task, paused)
			return e
		}
		return nil
	})
}
