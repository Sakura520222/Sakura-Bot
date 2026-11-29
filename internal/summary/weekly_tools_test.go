package summary

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/llm"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

type reportCompletionFunc func(context.Context, llm.CompleteRequest) (*llm.CompleteResponse, error)

func (f reportCompletionFunc) CompleteChat(ctx context.Context, req llm.CompleteRequest) (*llm.CompleteResponse, error) {
	return f(ctx, req)
}

func TestWeeklyReportKeepsToolConversationWithoutTokenOrRoundCap(t *testing.T) {
	const rounds = 28
	var completions, history, search int
	tools := &WeeklyTools{
		History: func(context.Context, ChannelHistoryQuery) (ChannelHistoryPage, error) {
			history++
			return ChannelHistoryPage{Messages: []ChannelHistoryMessage{{ID: 14, Text: "||剧透||", Link: "https://t.me/demo/14"}}}, nil
		},
		Search: func(_ context.Context, query string) (map[string]any, error) {
			search++
			if query != "public query" {
				t.Fatalf("wrong search query: %q", query)
			}
			return map[string]any{"results": []string{"https://example.test/source"}}, nil
		},
	}
	source := "开始" + strings.Repeat("原文", 4000) + "结尾"
	client := reportCompletionFunc(func(_ context.Context, req llm.CompleteRequest) (*llm.CompleteResponse, error) {
		if req.MaxTokens != nil || req.ToolChoice != "auto" || !strings.Contains(string(req.Tools), "channel_history") ||
			!strings.Contains(string(req.Tools), "web_search") || !strings.Contains(*req.Messages[1].Content, source) {
			t.Fatalf("weekly request capped, truncated or missing tools")
		}
		if len(req.Messages) != 2+completions*2 {
			t.Fatalf("tool conversation lost after %d requests", completions)
		}
		if completions > 0 {
			call := req.Messages[len(req.Messages)-2].ToolCalls[0]
			reply := req.Messages[len(req.Messages)-1]
			if reply.Role != "tool" || reply.ToolCallID != call.ID || reply.Content == nil || strings.Contains(*reply.Content, `"error"`) {
				t.Fatalf("tool result was not passed back: %+v", reply)
			}
		}
		if completions == rounds {
			return &llm.CompleteResponse{FinishReason: "stop", Content: "## 周报\n- **标题**：||剧透||"}, nil
		}
		fn := llm.FunctionCall{Name: "channel_history", Arguments: `{"before_id":15}`}
		if completions%2 == 1 {
			fn = llm.FunctionCall{Name: "web_search", Arguments: `{"query":"public query"}`}
		}
		completions++
		return &llm.CompleteResponse{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{{
			ID: fmt.Sprintf("call_%d", completions), Type: "function", Function: fn,
		}}}, nil
	})
	result, err := SummarizeComplete(t.Context(), []string{source}, "按主题整理", client, PipelineOptions{
		AuditDir: t.TempDir(), Model: "fixture", ContextTokens: 1000, OutputTokens: 500, WeeklyTools: tools,
	})
	if err != nil || result != "## 周报\n- **标题**：||剧透||" || history != rounds/2 || search != rounds/2 {
		t.Fatalf("unexpected weekly outcome: %q, %v, history=%d search=%d", result, err, history, search)
	}
}

type weekHistoryClient struct {
	mtproto.Messenger
	lastRef string
	rows    []*mtproto.IncomingMessage
}

func (c *weekHistoryClient) FetchChannelHistory(_ context.Context, ref string, _ time.Time, _ map[int]bool) ([]*mtproto.IncomingMessage, *mtproto.ChannelInfo, error) {
	c.lastRef = ref
	return c.rows, &mtproto.ChannelInfo{ID: 142, Username: "fixture"}, nil
}

func TestWeeklyHistoryUsesBoundChannelAndRetainsOriginalMask(t *testing.T) {
	date := time.Date(2026, 11, 20, 1, 0, 0, 0, time.UTC)
	history := &weekHistoryClient{rows: []*mtproto.IncomingMessage{
		{ID: 4, Date: date, Text: "较早消息"},
		{ID: 5, Date: date.Add(time.Hour), Text: "🌸剧透", Entities: []mtproto.EntitySpan{{Kind: "spoiler", Offset: 2, Length: 2}}},
	}}
	s := NewService(ServiceDeps{HistoryClient: func() mtproto.Messenger { return history }})
	tools := s.weeklyTools("@previous_name", -100142)
	q := ChannelHistoryQuery{From: "2026-11-20", To: "2026-11-21", Limit: 1}
	page, err := tools.History(t.Context(), q)
	if err != nil || history.lastRef != "-100142" || len(page.Messages) != 1 || page.Messages[0].Text != "🌸||剧透||" ||
		page.Messages[0].Link != "https://t.me/fixture/5" || page.NextBeforeID != 5 {
		t.Fatalf("unexpected scoped page: %+v, %s, %v", page, history.lastRef, err)
	}
	q.BeforeID = page.NextBeforeID
	rest, err := tools.History(t.Context(), q)
	if err != nil || len(rest.Messages) != 1 || rest.Messages[0].ID != 4 || rest.NextBeforeID != 0 {
		t.Fatalf("pagination did not reach older messages: %+v, %v", rest, err)
	}
}
