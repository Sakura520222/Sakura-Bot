// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package richtext

import (
	"html"
	"strings"
)

// Markdown keeps Telegram's native Rich Markdown parser in charge of the
// document. The supported inline HTML tag supplies Telegram's spoiler node.
func Markdown(text string) string { return spoilers(text, false, verbatim) }

// DraftMarkdown withholds an open spoiler until a streamed reply closes it.
func DraftMarkdown(text string) string { return spoilers(text, true, verbatim) }

// HTMLPreview escapes content and enables only the spoiler tags generated here.
func HTMLPreview(text string) string {
	return strings.ReplaceAll(spoilers(text, true, html.EscapeString), "\n", "<br>")
}

func verbatim(text string) string { return text }

func spoilers(text string, draft bool, render func(string) string) string {
	if !strings.Contains(text, "||") {
		return render(text)
	}
	var out strings.Builder
	var fence byte
	var fenceWidth int
	lines := strings.SplitAfter(text, "\n")
	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)
		if fence != 0 {
			n := run(trimmed, 0, fence)
			if indent <= 3 && n >= fenceWidth && strings.TrimSpace(trimmed[n:]) == "" {
				fence, fenceWidth = 0, 0
			}
			out.WriteString(render(line))
			continue
		}
		if indent <= 3 && len(trimmed) > 0 && (trimmed[0] == '`' || trimmed[0] == '~') {
			n := run(trimmed, 0, trimmed[0])
			if n >= 3 && (trimmed[0] != '`' || !strings.Contains(trimmed[n:], "`")) {
				fence, fenceWidth = trimmed[0], n
				out.WriteString(render(line))
				continue
			}
		}
		// Pipe-bordered GFM table rows use the same punctuation for cells.
		if indent >= 4 || strings.HasPrefix(trimmed, "\t") ||
			strings.HasPrefix(trimmed, "|") && !strings.HasPrefix(trimmed, "||") {
			out.WriteString(render(line))
			continue
		}
		if writeInline(&out, line, draft, render) {
			break
		}
	}
	return out.String()
}

func run(text string, at int, c byte) int {
	end := at
	for end < len(text) && text[end] == c {
		end++
	}
	return end - at
}

func writeInline(out *strings.Builder, line string, draft bool, render func(string) string) bool {
	written, open := 0, -1
	for i := 0; i < len(line); {
		switch line[i] {
		case '\\':
			i += 2
			continue
		case '`':
			width := run(line, i, '`')
			i += width
			for from := i; from < len(line); {
				offset := strings.IndexByte(line[from:], '`')
				if offset < 0 {
					break
				}
				at := from + offset
				n := run(line, at, '`')
				from = at + n
				if n == width {
					i = from
					break
				}
			}
			continue
		case '<':
			// Leave inline HTML attributes and literal code spans untouched.
			if end := strings.IndexByte(line[i:], '>'); end >= 0 {
				tag, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(line[i+1:i+end])), " ")
				i += end + 1
				if tag == "code" || tag == "pre" || tag == "tg-spoiler" {
					close := "</" + tag + ">"
					if end := strings.Index(strings.ToLower(line[i:]), close); end >= 0 {
						i += end + len(close)
					}
				}
				continue
			}
		case '|':
			width := run(line, i, '|')
			if width == 2 {
				if open < 0 {
					open = i
				} else if strings.TrimSpace(line[open+2:i]) != "" {
					out.WriteString(render(line[written:open]))
					out.WriteString("<tg-spoiler>")
					out.WriteString(render(line[open+2 : i]))
					out.WriteString("</tg-spoiler>")
					written, open = i+2, -1
				}
			}
			i += width
			continue
		}
		i++
	}
	if draft && open >= 0 {
		out.WriteString(render(line[written:open]))
		return true
	}
	out.WriteString(render(line[written:]))
	return false
}
