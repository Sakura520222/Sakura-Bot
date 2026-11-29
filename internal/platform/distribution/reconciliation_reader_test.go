// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package distribution

import (
	"context"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

type differenceReader struct {
	ReconciliationReader
	difference mtproto.ChannelChanges
}

func (r differenceReader) FetchChannelChanges(context.Context, int64, string, int64) (mtproto.ChannelChanges, error) {
	return r.difference, nil
}

func TestExternalSourceDifferenceTimeoutSchedulesFallback(t *testing.T) {
	work := ReconciliationWork{Side: ReconcileSource, Rule: Rule{External: &ExternalSource{}}, PTS: 19}
	reader := differenceReader{difference: mtproto.ChannelChanges{
		PTS: 20, Final: true, RetryAfter: 5 * time.Minute,
	}}
	got, err := ReadReconciliationPage(t.Context(), reader, work, "source", nil)
	if err != nil || got.State != ReconciliationCurrent || got.PTS != 20 ||
		got.Delay != 5*time.Minute || got.Earliest != 0 {
		t.Fatalf("external source should allow a socket wake before the fallback poll: %+v, %v", got, err)
	}
}
