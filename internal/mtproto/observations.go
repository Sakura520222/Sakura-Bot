// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mtproto

import (
	"context"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// ObserveFloodWaits records upstream RPC responses before callers handle retry delays.
func ObserveFloodWaits(account opmetrics.Account) telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
			err := next.Invoke(ctx, in, out)
			if _, limited := tgerr.AsFloodWait(err); limited {
				opmetrics.ObserveFloodWait(opmetrics.MTProto, account)
			}
			return err
		}
	})
}
