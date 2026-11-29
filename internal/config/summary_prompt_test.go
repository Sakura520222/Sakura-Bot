package config

import (
	"strings"
	"testing"
)

func TestSummaryDefaultUpgradeIncludesOriginalRulesAndNativeSpoiler(t *testing.T) {
	value := DefaultSummaryPrompt()
	if !strings.HasPrefix(value, summaryPromptBase) || !strings.Contains(value, "`||需隐藏的内容||`") {
		t.Fatalf("unexpected default: %q", value)
	}
	for _, prior := range []string{legacyDefaultSummaryPrompt, strings.TrimSpace(summaryPromptBase)} {
		if got := promptWithDefault(PromptSummary, prior, value); got != value {
			t.Fatal("saved previous default was not updated on read")
		}
	}
	const custom = "继续按我的格式写。"
	if got := promptWithDefault(PromptSummary, custom, value); got != custom {
		t.Fatalf("custom prompt changed: %q", got)
	}
	if got := SummaryPromptWithSpoiler(custom); !strings.HasPrefix(got, custom+"\n\n") || !strings.Contains(got, "`||需隐藏的内容||`") {
		t.Fatalf("generation lost custom text or spoiler instruction: %q", got)
	}
}
