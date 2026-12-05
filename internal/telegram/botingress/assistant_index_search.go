// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const assistantIndexLimit = 5

// AssistantIndexSearch verifies the enrollment and live Telegram source rights
// before returning hits and the exact enrollment revision that authorized them.
type AssistantIndexSearch func(context.Context, AssistantGrant, string, int) ([]knowledgearchive.Source, int64, error)

// AssistantIndexGate rechecks the saved enrollment revision in the transaction
// that locks the source and its grant before sending the reply.
type AssistantIndexGate func(context.Context, *database.TenantTx, AssistantGrant, int64) error

func (r *Runtime) UseAssistantIndexSearch(search AssistantIndexSearch, gate AssistantIndexGate) {
	r.assistantIndexSearch, r.assistantIndexGate = search, gate
}

func (r *Runtime) AssistantIndexSearchEnabled() bool {
	return r != nil && r.assistantIndexSearch != nil && r.assistantIndexGate != nil && r.assistantEngine != nil
}

func assistantQuestion(command string) bool { return command == "ask" || command == "search" }

func (r *Runtime) runAssistantIndexSearch(ctx, parent context.Context, e entry, grant AssistantGrant, tc tenant.Context) error {
	if !r.AssistantIndexSearchEnabled() {
		return r.genericReply(ctx, parent, e, "assistant.index_unavailable")
	}
	if e.body.Destination > 0 {
		locale, err := r.privateAssistantLocale(ctx, e)
		if err != nil {
			return r.retry(parent, e)
		}
		tc.Locale, grant.Locale = locale, locale
		ctx = tenant.WithContext(ctx, tc)
	}
	scoped := knowledgearchive.ForTelegram(ctx)
	hits, indexRevision, err := r.assistantIndexSearch(scoped, grant, e.body.Question, assistantIndexLimit)
	if errors.Is(err, knowledgearchive.ErrNoSources) || err == nil && len(hits) == 0 {
		return r.genericReply(ctx, parent, e, "assistant.no_sources")
	}
	if denied(err) {
		return r.finish(parent, e, "rejected")
	}
	if err != nil || indexRevision <= 0 {
		return r.genericReply(ctx, parent, e, "assistant.index_unavailable")
	}
	if _, _, err := r.assistantGrant(ctx, e); err != nil {
		if denied(err) {
			return r.finish(parent, e, "rejected")
		}
		return r.retry(parent, e)
	}
	sources, err := r.archive.ChannelIndexSources(scoped, grant.channel(), grant.ChannelVersion, indexRevision, assistantIndexLimit, hits[:min(len(hits), assistantIndexLimit)])
	if errors.Is(err, knowledgearchive.ErrNoSources) {
		return r.genericReply(ctx, parent, e, "assistant.no_sources")
	}
	if denied(err) || errors.Is(err, knowledgearchive.ErrChannelAIDisabled) {
		return r.finish(parent, e, "rejected")
	}
	if err != nil {
		return r.retry(parent, e)
	}
	reply, err := r.storeReplyWithIndexRevision(ctx, e, formatAssistantIndexReply(grant, sources), sources, indexRevision)
	if err != nil {
		return r.retry(parent, e)
	}
	return r.deliverAssistant(ctx, parent, e, reply)
}

func formatAssistantIndexReply(grant AssistantGrant, sources []knowledgearchive.Source) string {
	var answer strings.Builder
	answer.WriteString(i18n.TLang(grant.Locale, "assistant.index_results", nil))
	chatID, linkable := strings.CutPrefix(formatID(grant.SourceChat), "-100")
	for _, src := range sources {
		fmt.Fprintf(&answer, "\n\n[%d]", src.MessageID)
		if linkable && chatID != "" {
			fmt.Fprintf(&answer, " https://t.me/c/%s/%d", chatID, src.MessageID)
		}
		snippet := []rune(strings.Join(strings.Fields(src.Text), " "))
		if len(snippet) > 240 {
			snippet = append(snippet[:240], '…')
		}
		answer.WriteString("\n")
		answer.WriteString(string(snippet))
	}
	return answer.String()
}
