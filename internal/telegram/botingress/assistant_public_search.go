// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
)

const assistantPublicSearchCommand = "search_public"
const assistantPublicSearchLimit = 5

// AssistantPublicSearch must recheck public consent and evidence for each hit.
type AssistantPublicSearch func(context.Context, string, int) (AssistantPublicSearchResult, error)

type AssistantPublicSearchHit struct {
	Title, Excerpt, URL string
	PublishedAt         int64
}
type AssistantPublicSearchResult struct {
	Items   []AssistantPublicSearchHit
	Partial bool
}

func (r *Runtime) UseAssistantPublicSearch(search AssistantPublicSearch) {
	r.assistantPublicSearch = search
}

func (r *Runtime) AssistantPublicSearchEnabled() bool {
	return r != nil && r.assistantPublicSearch != nil
}

func (r *Runtime) routeAssistantPublicSearch(ctx context.Context, m *message, keywords string) (string, string, task, error) {
	if m.Thread < 0 {
		return "", "", task{}, nil
	}
	job := task{
		User: m.From.ID, ChatID: m.Chat.ID, Destination: m.Chat.ID, MessageID: m.ID, Topic: m.Thread,
		Command: assistantPublicSearchCommand,
	}
	if len(keywords) <= 512 {
		job.Question = keywords
	}
	switch m.Chat.Type {
	case "private":
		if m.Chat.ID == m.From.ID {
			return "assistant", tenant.DefaultTenantID, job, nil
		}
	case "group", "supergroup":
		if m.Chat.ID >= 0 {
			break
		}
		chat, err := r.repo.ResolveChatOwner(ctx, m.Chat.ID)
		if errors.Is(err, tenantstore.ErrNotFound) {
			break
		}
		if err != nil {
			return "", "", task{}, err
		}
		if chat.Enabled && (chat.ChatType == tenant.ChatTypeGroup || chat.ChatType == tenant.ChatTypeSupergroup) {
			job.Asset, job.Community = chat.ID, chat.CommunityID
			return "assistant", chat.TenantID, job, nil
		}
	}
	return "", "", task{}, nil
}

func (r *Runtime) runAssistantPublicSearch(ctx, parent context.Context, e entry) error {
	locale, err := r.publicSearchLocale(ctx, e)
	if denied(err) {
		return r.finish(parent, e, "rejected")
	}
	if err != nil {
		return r.retry(parent, e)
	}
	var reply string
	switch {
	case !r.AssistantPublicSearchEnabled():
		reply = i18n.TLang(locale, "assistant.public_search_unavailable", nil)
	case e.body.Question == "":
		reply = i18n.TLang(locale, "assistant.public_search_usage", nil)
	default:
		result, err := r.assistantPublicSearch(ctx, e.body.Question, assistantPublicSearchLimit)
		if err != nil {
			reply = i18n.TLang(locale, "assistant.public_search_unavailable", nil)
		} else {
			reply = formatAssistantPublicSearch(locale, result)
		}
	}
	// A rate-limit retry returns to this point with only the original
	// keywords. Never checkpoint public excerpts or expired consent.
	return r.sendAssistantPart(ctx, parent, e, savedReply{text: reply, count: 1}, ratelimit.PriorityInteractive)
}

func (r *Runtime) publicSearchLocale(ctx context.Context, e entry) (string, error) {
	if e.body.Destination > 0 {
		if e.tenant != tenant.DefaultTenantID || e.body.Destination != e.body.User || e.body.ChatID != e.body.User {
			return "", ErrAssistantGrant
		}
		return r.privateAssistantLocale(ctx, e)
	}
	chat, err := r.repo.ResolveChatOwner(ctx, e.body.ChatID)
	if err != nil {
		return "", err
	}
	if !chat.Enabled || chat.TenantID != e.tenant || chat.ID != e.body.Asset ||
		chat.CommunityID != e.body.Community || e.body.ChatID != e.body.Destination {
		return "", ErrAssistantGrant
	}
	if _, err := r.liveMember(ctx, e.body.ChatID, e.body.User); err != nil {
		return "", err
	}
	var locale string
	err = r.db.Raw().QueryRowContext(ctx, `SELECT locale FROM communities WHERE tenant_id=? AND id=?`,
		e.tenant, e.body.Community).Scan(&locale)
	return locale, err
}

var assistantPublicUsername = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

func assistantPublicLink(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "t.me" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return ""
	}
	channel, rawID, ok := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	if !ok || !assistantPublicUsername.MatchString(channel) {
		return ""
	}
	id, err := strconv.ParseUint(rawID, 10, 31)
	if err != nil || id == 0 {
		return ""
	}
	return "https://t.me/" + channel + "/" + strconv.FormatUint(id, 10)
}

func assistantPublicSnippet(s string, limit int) string {
	// Telegram may auto-link plain text. Leave the generated source citation
	// as the only link, and remove invisible format controls from excerpts.
	clean := strings.Map(func(r rune) rune {
		switch r {
		case '.', '。', '．', '｡':
			return '·'
		case ':':
			return '：'
		case '@':
			return '＠'
		case '#':
			return '＃'
		}
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	chars := []rune(strings.Join(strings.Fields(clean), " "))
	if len(chars) > limit {
		chars = append(chars[:limit], '…')
	}
	return string(chars)
}

func formatAssistantPublicSearch(locale string, result AssistantPublicSearchResult) string {
	items := make([]AssistantPublicSearchHit, 0, min(len(result.Items), assistantPublicSearchLimit))
	for _, hit := range result.Items {
		if link := assistantPublicLink(hit.URL); link != "" {
			hit.URL = link
			items = append(items, hit)
			if len(items) == assistantPublicSearchLimit {
				break
			}
		}
	}
	return formatAssistantPublicCitations(locale, items, result.Partial, "assistant.public_search_results", "assistant.public_search_empty")
}

func formatAssistantPublicCitations(locale string, items []AssistantPublicSearchHit, partial bool, headingKey, emptyKey string) string {
	var b strings.Builder
	if len(items) > 0 {
		b.WriteString(i18n.TLang(locale, headingKey, nil))
	} else {
		b.WriteString(i18n.TLang(locale, emptyKey, nil))
	}
	for _, hit := range items {
		b.WriteString("\n\n")
		if title := assistantPublicSnippet(hit.Title, 80); title != "" {
			b.WriteString(title)
			b.WriteString("\n")
		}
		if excerpt := assistantPublicSnippet(hit.Excerpt, 200); excerpt != "" {
			b.WriteString(excerpt)
			b.WriteString("\n")
		}
		b.WriteString(hit.URL)
	}
	if partial {
		b.WriteString("\n\n")
		b.WriteString(i18n.TLang(locale, "assistant.public_search_partial", nil))
	}
	return b.String()
}
