// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mtproto

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestInlineProfileButtonUsesTelegramPeerOrCallback(t *testing.T) {
	rows := [][]InlineButton{{{Text: "Profile", ProfileID: 12345, Data: "view"}}}
	fallback, ok := BuildInlineMarkup(rows).Rows[0].Buttons[0].Type.(*tg.InlineButtonTypeCallback)
	if !ok || string(fallback.Data) != "view" {
		t.Fatal("missing profile peer did not use the callback")
	}
	markup := buildInlineMarkup(rows, func(id int64) tg.InputUserClass {
		if id != 12345 {
			t.Fatalf("unexpected profile user: %d", id)
		}
		return &tg.InputUser{UserID: id, AccessHash: 4321}
	})
	profile, ok := markup.Rows[0].Buttons[0].Type.(*tg.InputInlineButtonTypeUserProfile)
	if !ok {
		t.Fatal("known member did not produce a native profile button")
	}
	if user, ok := profile.UserID.(*tg.InputUser); !ok || user.UserID != 12345 || user.AccessHash != 4321 {
		t.Fatal("native profile button lost its known member")
	}
}
