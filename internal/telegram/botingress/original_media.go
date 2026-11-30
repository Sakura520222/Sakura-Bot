// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
)

type originalMediaPrepare func(context.Context, distribution.ExternalMediaWork) (string, distribution.Outcome)

func (r *Runtime) UseOriginalMediaRelay(prepare originalMediaPrepare) {
	r.originalMedia = prepare
	r.distribution.EnableOriginalMediaRelay()
}

func (r *Runtime) prepareOriginalMedia(ctx context.Context, b distribution.Batch, source []distribution.Mapping) (map[int64]string, distribution.Outcome) {
	if b.Publish && len(source) > 1 && !externalAlbumSupported(source) ||
		!b.Publish && !replacementSupported(source[0].Desired.Kind) {
		return nil, distribution.Outcome{Status: "blocked", Code: "external_media_unsupported"}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				valid, err := r.distribution.RenewMediaPreparation(ctx, b)
				if err != nil || !valid {
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-done
	}()
	files := make(map[int64]string, len(source))
	for _, item := range source {
		file, out := r.originalMedia(ctx, distribution.ExternalMediaWork{Rule: b.Rule, Mapping: item})
		if out.Status != "" {
			return nil, out
		}
		if file == "" {
			return nil, distribution.Outcome{Status: "failed", Code: "external_media_unavailable"}
		}
		files[item.SourceID] = file
	}
	return files, distribution.Outcome{}
}
