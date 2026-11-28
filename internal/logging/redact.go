// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package logging

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const masked = "[REDACTED]"

const credentialName = `(?:[a-z0-9_-]+[_-])?(?:(?:access|refresh|bot|id|webhook)?token|(?:client|webhook)?secret|password|passwd|cookie|authorization|api[_-]?key|api[_-]?hash|app[_-]?hash|session(?:[_-]?(?:id|data|box|key|string))?|credentials?|dsn|private[_-]?key|signature)`

var (
	credentialKey = regexp.MustCompile(`(?i)^` + credentialName + `$`)
	headerValue   = regexp.MustCompile(`(?im)(\b(?:authorization|proxy[-_]authorization|set[-_]cookie|cookie)\b["']?[ \t]*[=:][ \t]*)[^\r\n]*`)
	assignedValue = regexp.MustCompile(`(?i)(\b` + credentialName + `\b["']?[ \t]*[=:][ \t]*)(?:\[REDACTED\]|[\[{][^\r\n]*|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|(?:bearer|basic)[ \t]+[^\s,;)}\]]+|[^\s&,;)}\]]+)`)
	authValue     = regexp.MustCompile(`(?i)(\b(?:bearer|basic)[ \t]+)[a-z0-9._~+/-]+=*`)
	urlPassword   = regexp.MustCompile(`((?:https?|redis|rediss|mysql)://)[^/\s@]+@`)
	driverSecret  = regexp.MustCompile(`(\b[\w.-]+:)[^@\s]+(@(?:tcp|unix)\()`)
	telegramToken = regexp.MustCompile(`(?i)[0-9]{3,}(?::|%3a)[a-z0-9_-]{10,}`)
	commonToken   = regexp.MustCompile(`\b(?:sk-[a-zA-Z0-9_-]{12,}|eyJ[a-zA-Z0-9_-]{8,}\.[a-zA-Z0-9_-]{8,}\.[a-zA-Z0-9_-]{8,})\b`)
)

// RedactText removes credentials that occur in formatted messages and error strings.
func RedactText(text string) string {
	text = headerValue.ReplaceAllString(text, "$1"+masked)
	text = assignedValue.ReplaceAllString(text, "$1"+masked)
	text = authValue.ReplaceAllString(text, "$1"+masked)
	text = urlPassword.ReplaceAllString(text, "$1"+masked+"@")
	text = driverSecret.ReplaceAllString(text, "$1"+masked+"$2")
	text = telegramToken.ReplaceAllString(text, masked)
	return commonToken.ReplaceAllString(text, masked)
}

func safeValue(v slog.Value) string {
	if v.Kind() == slog.KindAny {
		switch value := v.Any().(type) {
		case nil:
			return "null"
		case error:
			return RedactText(value.Error())
		default:
			// Opaque driver objects, requests and payloads may contain credentials.
			return fmt.Sprintf("<%T>", value)
		}
	}
	return RedactText(v.String())
}

func safeLine(msg string) string {
	var b strings.Builder
	for _, r := range msg {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			quoted := strconv.QuoteRuneToASCII(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func field(b *strings.Builder, key, value string) {
	b.WriteByte(' ')
	b.WriteString(key)
	b.WriteByte('=')
	if value == "" || strings.ContainsAny(value, "=\\\"") || strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		b.WriteString(strconv.Quote(value))
		return
	}
	b.WriteString(value)
}

func appendAttribute(b *strings.Builder, prefix string, a slog.Attr) {
	if a.Equal(slog.Attr{}) {
		return
	}
	key := a.Key
	if prefix != "" && key != "" {
		key = prefix + "." + key
	} else if key == "" {
		key = prefix
	}
	for _, part := range strings.Split(key, ".") {
		if credentialKey.MatchString(part) {
			field(b, safeLine(RedactText(key)), masked)
			return
		}
	}
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		for _, child := range v.Group() {
			appendAttribute(b, key, child)
		}
		return
	}
	if key != "" {
		field(b, safeLine(RedactText(key)), safeValue(v))
	}
}

func renderAttrs(ctx context.Context, pre []slog.Attr, group string, r slog.Record) string {
	op := operationFrom(ctx)
	tc, _ := tenant.FromContext(ctx)
	if tc.TenantID == "" {
		tc.TenantID, tc.CommunityID, tc.ActorID = op.tenantID, op.communityID, op.actorID
	}
	if tc.TraceID != "" && op.traceID == "" {
		op.traceID = tc.TraceID
	}
	scope := [...]struct{ key, value string }{
		{"tenant_id", tc.TenantID},
		{"community_id", tc.CommunityID},
		{"actor_id", tc.ActorID},
		{"trace_id", op.traceID},
		{"account_id", op.accountID},
	}
	var b strings.Builder
	add := func(prefix string, a slog.Attr) {
		if prefix == "" {
			for i := range scope {
				if a.Key == scope[i].key {
					if scope[i].value == "" {
						scope[i].value = safeValue(a.Value.Resolve())
					}
					return
				}
			}
		}
		appendAttribute(&b, prefix, a)
	}
	for _, a := range pre {
		add("", a)
	}
	r.Attrs(func(a slog.Attr) bool {
		add(group, a)
		return true
	})
	for _, value := range scope {
		field(&b, value.key, RedactText(value.value))
	}
	return b.String()
}
