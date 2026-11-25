package botingress

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/agentruntime"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type agentApprovalService interface {
	TelegramDecision(context.Context, int64, string, string, *bool) (agentruntime.TelegramApproval, error)
}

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
func (r *Runtime) handleAgentApproval(ctx context.Context, e entry) error {
	if r.agents == nil || r.customOwner != "" || e.body.AgentActor == "" {
		return r.finish(ctx, e, "invalid")
	}
	var decision *bool
	if e.kind == "agent_decision" {
		ok := e.body.AgentChoice == "y"
		if !ok && e.body.AgentChoice != "n" {
			return r.finish(ctx, e, "invalid")
		}
		decision = &ok
	}
	work := tenant.WithContext(ctx, tenant.Context{TenantID: e.tenant})
	a, err := r.agents.TelegramDecision(work, e.body.User, e.body.AgentRef, e.body.AgentActor, decision)
	if agentAccessError(err) {
		return r.finish(ctx, e, "rejected")
	}
	if err != nil {
		return r.retry(ctx, e)
	}
	if a.TenantID != e.tenant {
		return r.finish(ctx, e, "invalid")
	}
	if decision != nil {
		// A failed/expired Telegram acknowledgment must not replay an accepted finance/asset decision.
		var ack bool
		_ = r.api.CallMethod(ctx, r.token, "answerCallbackQuery", map[string]any{"callback_query_id": e.body.CallbackID, "text": "审批决定已记录"}, &ack)
		return r.finish(ctx, e, "done")
	}
	keyboard := map[string]any{"inline_keyboard": [][]map[string]string{{{"text": "批准此次操作", "callback_data": "ag_y_" + e.body.AgentRef}, {"text": "拒绝", "callback_data": "ag_n_" + e.body.AgentRef}}}}
	text := fmt.Sprintf("Agent L3 审批\n操作：%s\n目标：%s\n参数：%s", a.Tool, a.Target, a.Args)
	return r.sendPrivateReply(ctx, e, tg.DirectSendMessageParams{ChatID: e.body.User, Text: text, ReplyMarkup: keyboard, DisableWebPagePreview: true})
}
