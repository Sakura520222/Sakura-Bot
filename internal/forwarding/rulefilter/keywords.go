// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package rulefilter

import "strings"

// Keywords applies the original forwarding rule's case-insensitive keywords.
func Keywords(text string, include, exclude []string) bool {
	if len(include) == 0 && len(exclude) == 0 {
		return true
	}
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	for _, term := range exclude {
		if term != "" && strings.Contains(lower, strings.ToLower(term)) {
			return false
		}
	}
	for _, term := range include {
		if term != "" && strings.Contains(lower, strings.ToLower(term)) {
			return true
		}
	}
	return len(include) == 0
}
