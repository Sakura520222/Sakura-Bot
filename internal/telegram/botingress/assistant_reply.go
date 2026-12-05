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

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
)

const (
	assistantInlineReplyBytes = 1<<24 - 1 // MySQL MEDIUMTEXT bound in bytes.
	assistantPartWriteBatch   = 16
	// Older workers reject the cursor of an empty inline list. This keeps a
	// rollback from treating a sharded reply as absent or already delivered.
	assistantShardedReply = "[]"
	// V78 can read the [] marker. Use a distinct invalid legacy cursor so an
	// older worker cannot deliver a checkpoint before its call is settled.
	assistantBilledReply = "null"
)

var errInvalidAssistantReply = errors.New("invalid assistant reply checkpoint")

type savedReply struct {
	text           string
	refs           []knowledgearchive.Source
	part, count    int
	indexRevision  int64
	awaitingLedger bool
}

type assistantIndexEvidence struct {
	Sources  []knowledgearchive.Source `json:"sources"`
	Revision int64                     `json:"index_revision"`
}

func (r *Runtime) assistantRequestKey(e entry) string {
	return "tg-assistant-" + formatID(r.botID) + "-" + formatID(e.id)
}

func (r *Runtime) loadReply(ctx context.Context, e entry) (savedReply, bool, error) {
	var data, src string
	var callID, billingState sql.NullString
	var out savedReply
	db := r.db.Raw()
	err := db.QueryRowContext(ctx, `SELECT r.chunks,r.evidence,r.next_part,r.billing_call_id,c.state
		FROM assistant_replies r
		LEFT JOIN billing_exposures b ON b.tenant_id=r.tenant_id AND b.id=r.billing_call_id AND b.idempotency_key=?
		LEFT JOIN billing_inference_calls c ON c.tenant_id=b.tenant_id AND c.id=b.id
		WHERE r.tenant_id=? AND r.bot_id=? AND r.update_id=?`, "completion:"+r.assistantRequestKey(e),
		e.tenant, r.botID, e.id).Scan(&data, &src, &out.part, &callID, &billingState)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	if callID.Valid {
		if data != assistantBilledReply || !billingState.Valid {
			return out, true, errInvalidAssistantReply
		}
		switch billingState.String {
		case "ready":
			out.awaitingLedger = true
			return out, true, nil
		case "settled":
		default:
			return out, true, errInvalidAssistantReply
		}
	} else if data == assistantBilledReply {
		return out, true, errInvalidAssistantReply
	}
	if e.body.Command == "search" && !callID.Valid && strings.HasPrefix(src, "{") {
		var evidence assistantIndexEvidence
		if err := json.Unmarshal([]byte(src), &evidence); err != nil || evidence.Revision <= 0 || len(evidence.Sources) == 0 {
			return out, true, errInvalidAssistantReply
		}
		out.refs, out.indexRevision = evidence.Sources, evidence.Revision
	} else if err = json.Unmarshal([]byte(src), &out.refs); err != nil {
		return out, true, errInvalidAssistantReply
	}
	if callID.Valid && len(out.refs) == 0 || e.body.Command == "search" && len(out.refs) > 0 && out.indexRevision <= 0 {
		return out, true, errInvalidAssistantReply
	}
	if data == assistantShardedReply || data == assistantBilledReply {
		// Load the current part only. Reading all pending parts for every send
		// would make a large answer repeatedly consume database bandwidth.
		err = db.QueryRowContext(ctx, `SELECT part_text,part_count FROM assistant_reply_parts
			WHERE tenant_id=? AND bot_id=? AND update_id=? AND part_number=?`, e.tenant, r.botID, e.id, out.part).Scan(&out.text, &out.count)
		if errors.Is(err, sql.ErrNoRows) {
			return out, true, errInvalidAssistantReply
		}
		if err != nil {
			return out, true, err
		}
	} else {
		var chunks []string
		if err = json.Unmarshal([]byte(data), &chunks); err != nil {
			return out, true, errInvalidAssistantReply
		}
		out.count = len(chunks)
		if out.part >= 0 && out.part < out.count {
			out.text = chunks[out.part]
		}
	}
	if out.part < 0 || out.part >= out.count || out.text == "" {
		return out, true, errInvalidAssistantReply
	}
	return out, true, nil
}

// A claimed exposure without a reply can belong to a pre-V79 worker or to
// an interrupted checkpoint. The receipt can be missing in either case.
func (r *Runtime) assistantAccounting(ctx context.Context, e entry) (claimed, pending bool, err error) {
	return r.assistantAccountingForKey(ctx, e, "completion:"+r.assistantRequestKey(e))
}

func (r *Runtime) assistantAccountingForKey(ctx context.Context, e entry, ledgerKey string) (claimed, pending bool, err error) {
	var state sql.NullString
	err = r.db.Raw().QueryRowContext(ctx, `SELECT c.state FROM billing_exposures b
		LEFT JOIN billing_inference_calls c ON c.tenant_id=b.tenant_id AND c.id=b.id
		WHERE b.tenant_id=? AND b.idempotency_key=?`, e.tenant, ledgerKey).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	switch state.String {
	case "admitted", "sending", "ready", "voiding":
		return true, true, nil
	default:
		return true, false, nil
	}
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

type assistantReplyWrite struct {
	reply    savedReply
	inline   string
	evidence string
	parts    []string
}

func prepareAssistantReply(text string, refs []knowledgearchive.Source, billed bool) (assistantReplyWrite, error) {
	parts := splitTelegram(text)
	if len(parts) == 0 || billed && len(refs) == 0 {
		return assistantReplyWrite{}, errInvalidAssistantReply
	}
	out := assistantReplyWrite{reply: savedReply{text: parts[0], count: len(parts)}, inline: assistantShardedReply, parts: parts}
	for _, v := range refs {
		out.reply.refs = append(out.reply.refs, knowledgearchive.Source{MessageID: v.MessageID, Revision: v.Revision})
	}
	if billed {
		out.inline = assistantBilledReply
	} else if len(text) <= assistantInlineReplyBytes {
		msg, err := inlineAssistantReply(parts)
		if err != nil {
			return out, err
		}
		if msg != nil {
			out.inline, out.parts = string(msg), nil
		}
	}
	sources, err := json.Marshal(out.reply.refs)
	out.evidence = string(sources)
	return out, err
}

func (r *Runtime) writeReply(ctx context.Context, exec func(context.Context, string, ...any) (sql.Result, error), e entry, reply assistantReplyWrite, callID any) error {
	res, err := exec(ctx, `INSERT INTO assistant_replies(tenant_id,bot_id,update_id,chunks,evidence,next_part,expires_at,billing_call_id)
		SELECT tenant_id,bot_id,update_id,?,?,0,?,? FROM telegram_webhook_inbox
		WHERE tenant_id=? AND account_id=? AND bot_id=? AND update_id=? AND status='working' AND lease_id=?`,
		reply.inline, reply.evidence, r.now().Add(24*time.Hour).UnixMilli(), callID, e.tenant, r.account, r.botID, e.id, e.lease)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrAssistantConflict
	}
	for first := 0; first < len(reply.parts); first += assistantPartWriteBatch {
		parts := reply.parts[first:min(first+assistantPartWriteBatch, len(reply.parts))]
		args := make([]any, 0, len(parts)*6)
		for i, part := range parts {
			args = append(args, e.tenant, r.botID, e.id, first+i, len(reply.parts), part)
		}
		if _, err := exec(ctx, `INSERT INTO assistant_reply_parts(tenant_id,bot_id,update_id,part_number,part_count,part_text)
			VALUES (?,?,?,?,?,?)`+strings.Repeat(",(?,?,?,?,?,?)", len(parts)-1), args...); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) storeReply(ctx context.Context, e entry, text string, refs []knowledgearchive.Source) (savedReply, error) {
	return r.storeReplyWithIndexRevision(ctx, e, text, refs, 0)
}

func (r *Runtime) storeReplyWithIndexRevision(ctx context.Context, e entry, text string, refs []knowledgearchive.Source, indexRevision int64) (savedReply, error) {
	out, err := prepareAssistantReply(text, refs, false)
	if err != nil {
		return savedReply{}, err
	}
	if indexRevision > 0 {
		evidence, err := json.Marshal(assistantIndexEvidence{Sources: out.reply.refs, Revision: indexRevision})
		if err != nil {
			return savedReply{}, err
		}
		out.evidence = string(evidence)
		out.reply.indexRevision = indexRevision
	}
	db := r.db.Raw()
	if len(out.parts) == 0 {
		return out.reply, r.writeReply(ctx, db.ExecContext, e, out, nil)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return savedReply{}, err
	}
	defer tx.Rollback()
	if err := r.writeReply(ctx, tx.ExecContext, e, out, nil); err != nil {
		return savedReply{}, err
	}
	return out.reply, tx.Commit()
}

func (r *Runtime) assistantCheckpoint(e entry) AssistantReplyCheckpoint {
	return func(ctx context.Context, tx *database.TenantTx, callID, text string, refs []knowledgearchive.Source) error {
		if tx == nil || tx.TenantID() != e.tenant || len(callID) != 32 {
			return errInvalidAssistantReply
		}
		reply, err := prepareAssistantReply(text, refs, true)
		if err != nil {
			return err
		}
		if err := r.lockAssistantReplyLease(ctx, tx, e); err != nil {
			return err
		}
		return r.writeReply(ctx, tx.ExecContext, e, reply, callID)
	}
}

func (r *Runtime) lockAssistantReplyLease(ctx context.Context, tx *database.TenantTx, e entry) error {
	query := `SELECT 1 FROM telegram_webhook_inbox WHERE tenant_id=? AND account_id=? AND bot_id=? AND update_id=?
		AND status='working' AND lease_id=? AND available_at>?`
	if r.dialect == database.DialectMySQL {
		query += " FOR UPDATE"
	}
	row, err := tx.QueryRowContext(ctx, query, e.tenant, r.account, r.botID, e.id, e.lease, r.now().UnixMilli())
	if err != nil {
		return err
	}
	var active int
	if err := row.Scan(&active); errors.Is(err, sql.ErrNoRows) {
		return ErrAssistantConflict
	} else {
		return err
	}
}
