// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
)

const (
	assistantInlineReplyBytes = 1<<24 - 1 // MySQL MEDIUMTEXT bound in bytes.
	assistantPartWriteBatch   = 16
	// Older workers reject the cursor of an empty inline list. This keeps a
	// rollback from treating a sharded reply as absent or already delivered.
	assistantShardedReply = "[]"
)

type savedReply struct {
	text        string
	refs        []knowledgearchive.Source
	part, count int
}

func (r *Runtime) loadReply(ctx context.Context, e entry) (savedReply, bool, error) {
	var data, src string
	var out savedReply
	db := r.db.Raw()
	err := db.QueryRowContext(ctx, `SELECT chunks,evidence,next_part FROM assistant_replies WHERE tenant_id=? AND bot_id=? AND update_id=?`,
		e.tenant, r.botID, e.id).Scan(&data, &src, &out.part)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	if err = json.Unmarshal([]byte(src), &out.refs); err != nil {
		return out, false, err
	}
	if data == assistantShardedReply {
		// Load the current part only. Reading all pending parts for every send
		// would make a large answer repeatedly consume database bandwidth.
		err = db.QueryRowContext(ctx, `SELECT part_text,part_count FROM assistant_reply_parts
			WHERE tenant_id=? AND bot_id=? AND update_id=? AND part_number=?`, e.tenant, r.botID, e.id, out.part).Scan(&out.text, &out.count)
		if err != nil {
			return out, false, err
		}
	} else {
		var chunks []string
		if err = json.Unmarshal([]byte(data), &chunks); err != nil {
			return out, false, err
		}
		out.count = len(chunks)
		if out.part >= 0 && out.part < out.count {
			out.text = chunks[out.part]
		}
	}
	if out.part < 0 || out.part >= out.count || out.text == "" {
		return out, false, errors.New("invalid assistant reply cursor")
	}
	return out, true, nil
}

func splitTelegram(s string) []string {
	var out []string
	start, units := 0, 0
	for i, ch := range s {
		size := 1
		if ch > 0xffff {
			size = 2
		}
		if units+size > 3900 {
			out = append(out, s[start:i])
			start = i
			units = 0
		}
		units += size
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func inlineAssistantReply(chunks []string) ([]byte, error) {
	data := []byte{'['}
	for i, chunk := range chunks {
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return nil, err
		}
		size := len(data) + len(encoded) + 1 // Include the closing bracket.
		if i > 0 {
			size++
		}
		if size > assistantInlineReplyBytes {
			return nil, nil
		}
		if i > 0 {
			data = append(data, ',')
		}
		data = append(data, encoded...)
	}
	return append(data, ']'), nil
}

func (r *Runtime) storeReply(ctx context.Context, e entry, text string, refs []knowledgearchive.Source) (savedReply, error) {
	chunks := splitTelegram(text)
	if len(chunks) == 0 {
		return savedReply{}, errors.New("empty assistant answer")
	}
	out := savedReply{text: chunks[0], count: len(chunks)}
	for _, v := range refs {
		out.refs = append(out.refs, knowledgearchive.Source{MessageID: v.MessageID, Revision: v.Revision})
	}
	var msg []byte
	if len(text) <= assistantInlineReplyBytes {
		var err error
		msg, err = inlineAssistantReply(chunks)
		if err != nil {
			return out, err
		}
	}
	sources, err := json.Marshal(out.refs)
	if err != nil {
		return out, err
	}
	writeReply := func(exec func(context.Context, string, ...any) (sql.Result, error), inline string) error {
		res, err := exec(ctx, `INSERT INTO assistant_replies(tenant_id,bot_id,update_id,chunks,evidence,next_part,expires_at)
			SELECT tenant_id,bot_id,update_id,?,?,0,? FROM telegram_webhook_inbox
			WHERE tenant_id=? AND account_id=? AND bot_id=? AND update_id=? AND status='working' AND lease_id=?`,
			inline, string(sources), r.now().Add(24*time.Hour).UnixMilli(), e.tenant, r.account, r.botID, e.id, e.lease)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if n != 1 && err == nil {
			return ErrAssistantConflict
		}
		return err
	}
	db := r.db.Raw()
	if msg != nil {
		return out, writeReply(db.ExecContext, string(msg))
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err := writeReply(tx.ExecContext, assistantShardedReply); err != nil {
		return out, err
	}
	for first := 0; first < len(chunks); first += assistantPartWriteBatch {
		parts := chunks[first:min(first+assistantPartWriteBatch, len(chunks))]
		args := make([]any, 0, len(parts)*6)
		for i, part := range parts {
			args = append(args, e.tenant, r.botID, e.id, first+i, len(chunks), part)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO assistant_reply_parts(tenant_id,bot_id,update_id,part_number,part_count,part_text)
			VALUES (?,?,?,?,?,?)`+strings.Repeat(",(?,?,?,?,?,?)", len(parts)-1), args...); err != nil {
			return out, err
		}
	}
	return out, tx.Commit()
}
