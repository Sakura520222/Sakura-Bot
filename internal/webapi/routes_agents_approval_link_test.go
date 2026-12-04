package webapi

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/agentruntime"
)

func TestAgentTelegramApprovalLinkRequiresCurrentMainIdentity(t *testing.T) {
	ctx := t.Context()
	detail := agentruntime.Detail{
		Run:        agentruntime.Run{ID: strings.Repeat("a", 32), Step: 1, State: "approval", Deadline: time.Now().Add(time.Minute).UnixMilli()},
		Steps:      []agentruntime.Step{{Number: 1, State: "approval", Tool: "delete_draft", Args: `{"draft_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`}},
		CanApprove: true, LinkedTelegram: true,
	}
	s := &Server{deps: Deps{BindingBotIdentity: func(context.Context) (int64, string) {
		t.Error("Agent approval consulted the onboarding Bot identity")
		return 42, "fixture_binding_bot"
	}}}
	if got := s.agentTelegramApprovalURL(ctx, detail); got != "" {
		t.Fatalf("approval link offered without a Main Agent receiver: %s", got)
	}
	var calls int
	s.deps.AgentApprovalBotIdentity = func(context.Context) (int64, string) {
		calls++
		return 123, "fixture_agent_bot"
	}
	want := "https://t.me/fixture_agent_bot?start=ag_" + agentruntime.TelegramRef(detail.Run, detail.Steps[0])
	if got := s.agentTelegramApprovalURL(ctx, detail); got != want || calls != 1 {
		t.Fatalf("wrong approval link or Main Bot lookup count: %q, %d", got, calls)
	}
	detail.Run.Deadline = time.Now().UnixMilli()
	if got := s.agentTelegramApprovalURL(ctx, detail); got != "" || calls != 1 {
		t.Fatalf("expired approval exposed a link or queried Telegram: %q, %d", got, calls)
	}
}
