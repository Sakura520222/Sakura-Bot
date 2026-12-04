package botingress

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/agentruntime"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type agentApprovalService interface {
	TelegramDecision(context.Context, int64, string, string, *bool) (agentruntime.TelegramApproval, error)
	TelegramDecisionWithReceipt(context.Context, int64, string, string, bool, func(context.Context, *database.TenantTx) error) (agentruntime.TelegramApproval, error)
}

var errAgentDecisionReceiptLost = errors.New("agent decision inbox receipt is no longer leased")

func (r *Runtime) UseAgentApprovals(a agentApprovalService) { r.agents = a }

type agentCallback struct {
	ID      string   `json:"id"`
	Data    string   `json:"data"`
	Message *message `json:"message"`
	Inline  string   `json:"inline_message_id"`
	From    struct {
		ID  int64 `json:"id"`
		Bot bool  `json:"is_bot"`
	} `json:"from"`
}

func agentAccessError(err error) bool {
	return errors.Is(err, agentruntime.ErrDenied) || errors.Is(err, agentruntime.ErrMissing) || errors.Is(err, agentruntime.ErrConflict) || errors.Is(err, agentruntime.ErrInput)
}
func (r *Runtime) routeAgent(ctx context.Context, u update) (bool, string, string, task, error) {
	var job task
	kind := "agent_preview"
	if cb := u.Callback; cb != nil {
		if !strings.HasPrefix(cb.Data, "ag_") {
			return false, "", "", job, nil
		}
		m := cb.Message
		if cb.From.Bot || cb.From.ID <= 0 || cb.Inline != "" || cb.ID == "" || len(cb.ID) > 128 || m == nil || m.Chat.Type != "private" || m.Chat.ID != cb.From.ID || m.From == nil || !m.From.Bot || m.From.ID != r.botID || m.ViaBot != nil || m.Forward != nil || m.BusinessID != "" {
			return true, "", "", job, nil
		}
		parts := strings.SplitN(cb.Data, "_", 3)
		if len(parts) != 3 || (parts[1] != "y" && parts[1] != "n") {
			return true, "", "", job, nil
		}
		job.User, job.AgentRef, job.AgentChoice, job.CallbackID = cb.From.ID, parts[2], parts[1], cb.ID
		kind = "agent_decision"
	} else {
		m := u.Message
		if m == nil {
			return false, "", "", job, nil
		}
		fields := strings.Fields(m.Text)
		if len(fields) != 2 || fields[0] != "/start" || !strings.HasPrefix(fields[1], "ag_") {
			return false, "", "", job, nil
		}
		if m.Chat.Type != "private" || m.From == nil || m.From.Bot || m.From.ID <= 0 || m.From.ID != m.Chat.ID || m.ViaBot != nil || m.Forward != nil || m.SenderChat != nil || m.GuestUser != nil || m.GuestChat != nil || m.BusinessID != "" {
			return true, "", "", job, nil
		}
		job.User = m.From.ID
		job.AgentRef = strings.TrimPrefix(fields[1], "ag_")
	}
	a, err := r.agents.TelegramDecision(ctx, job.User, job.AgentRef, "", nil)
	if agentAccessError(err) {
		return true, "", "", task{}, nil
	}
	if err != nil {
		return true, "", "", task{}, err
	}
	job.AgentActor = a.Actor
	return true, kind, a.TenantID, job, nil
}
func (r *Runtime) handleAgentApproval(ctx, parent context.Context, e entry) error {
	if r.agents == nil || r.customOwner != "" || e.body.AgentActor == "" {
		return r.finish(parent, e, "invalid")
	}
	work := tenant.WithContext(ctx, tenant.Context{TenantID: e.tenant})
	if e.kind == "agent_decision" {
		return r.handleAgentDecision(work, parent, e)
	}
	a, err := r.agents.TelegramDecision(work, e.body.User, e.body.AgentRef, e.body.AgentActor, nil)
	if agentAccessError(err) {
		return r.finish(parent, e, "rejected")
	}
	if err != nil {
		return r.retry(parent, e)
	}
	if a.TenantID != e.tenant {
		return r.finish(parent, e, "invalid")
	}
	keyboard := map[string]any{"inline_keyboard": [][]map[string]string{{{"text": "批准此次操作", "callback_data": "ag_y_" + e.body.AgentRef}, {"text": "拒绝", "callback_data": "ag_n_" + e.body.AgentRef}}}}
	text := fmt.Sprintf("Agent L3 审批\n操作：%s\n目标：%s\n参数：%s", a.Tool, a.Target, a.Args)
	return r.sendPrivateReply(ctx, e, tg.DirectSendMessageParams{ChatID: e.body.User, Text: text, ReplyMarkup: keyboard, DisableWebPagePreview: true})
}

func (r *Runtime) handleAgentDecision(ctx, parent context.Context, e entry) error {
	approve := e.body.AgentChoice == "y"
	if !approve && e.body.AgentChoice != "n" {
		return r.finish(parent, e, "invalid")
	}
	result, err := r.agents.TelegramDecisionWithReceipt(ctx, e.body.User, e.body.AgentRef, e.body.AgentActor, approve,
		func(c context.Context, tx *database.TenantTx) error {
			return r.finishAgentDecision(c, tx, e, "done")
		})
	if errors.Is(err, errAgentDecisionReceiptLost) {
		// The transaction rolled back. The current owner of the receipt,
		// if any, can recover it without this worker retrying the decision.
		return nil
	}
	if agentAccessError(err) {
		scoped := tenant.WithContext(parent, tenant.Context{TenantID: e.tenant})
		err := r.db.Scoped().WithTenantTx(scoped, nil, func(tx *database.TenantTx) error {
			return r.finishAgentDecision(scoped, tx, e, "rejected")
		})
		if errors.Is(err, errAgentDecisionReceiptLost) {
			return nil
		}
		if err != nil {
			return err
		}
		r.answerAgentDecision(parent, e.body.CallbackID, "审批已失效或已处理")
		return nil
	}
	if err != nil {
		return r.retry(parent, e)
	}
	if result.TenantID == e.tenant {
		r.answerAgentDecision(parent, e.body.CallbackID, "审批决定已记录")
	}
	return nil
}

func (r *Runtime) finishAgentDecision(ctx context.Context, tx *database.TenantTx, e entry, state string) error {
	if tx == nil || e.tenant == "" || e.tenant != tx.TenantID() || e.lease == "" {
		return errAgentDecisionReceiptLost
	}
	const condition = ` WHERE tenant_id=? AND account_id=? AND bot_id=? AND update_id=? AND partition_key=? AND lease_id=?
		AND kind='agent_decision' AND status='working' AND EXISTS (SELECT 1 FROM tenants t WHERE t.id=? AND t.status='active')`
	args := []any{e.tenant, r.account, r.botID, e.id, e.partition, e.lease, e.tenant}
	check := `SELECT 1 FROM telegram_webhook_inbox` + condition
	if r.dialect == database.DialectMySQL {
		check += " FOR UPDATE"
	}
	row, err := tx.QueryRowContext(ctx, check, args...)
	if err != nil {
		return err
	}
	var present int
	if err = row.Scan(&present); errors.Is(err, sql.ErrNoRows) {
		return errAgentDecisionReceiptLost
	} else if err != nil {
		return err
	}
	// Check expiry after taking the receipt lock, since another transaction
	// may have delayed acquisition even when the lease identity is unchanged.
	updateArgs := append([]any{state}, args...)
	updateArgs = append(updateArgs, r.now().UnixMilli())
	result, err := tx.ExecContext(ctx, `UPDATE telegram_webhook_inbox SET status=?,payload='',lease_id=''`+condition+
		` AND available_at>?`, updateArgs...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return errAgentDecisionReceiptLost
	}
	return err
}

func (r *Runtime) answerAgentDecision(ctx context.Context, callbackID, text string) {
	ack, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var answered bool
	_ = r.api.CallMethod(ack, r.token, "answerCallbackQuery", map[string]any{"callback_query_id": callbackID, "text": text}, &answered)
}
