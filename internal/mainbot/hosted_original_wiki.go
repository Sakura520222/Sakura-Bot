// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package mainbot

import (
	"context"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
)

// OpenHostedOriginalWiki prepares the legacy HTTP services only. Neither a
// Telegram session nor the local event spool belongs to a Web replica.
func OpenHostedOriginalWiki(ctx context.Context, cfg *config.Config, mgr *db.Manager, media *mediaassets.Store) (*wiki.Runtime, error) {
	store := wiki.NewStore(mgr.DB)
	if e := store.UseMedia(media, cfg.Env.Get("WIKI_MEDIA_MODE")); e != nil {
		return nil, e
	}
	return wiki.NewHostedHTTPRuntime(ctx, store, cfg, tenantstore.ExpandLegacyOnConnection)
}
