// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

// The legacy services have one configuration and one data namespace. Explicit
// references may keep operating there until a chat is bound. A live binding
// always overrides these references, including disabled or foreign bindings.
type legacyOwnership struct {
	requireBinding bool
	owner          func(context.Context, int64) (*tenant.ManagedChat, error)
	wiki           func(context.Context, int64) (bool, error)
	clients        func() []*mtproto.Client
	mu             sync.RWMutex
	ids            map[int64]bool
	aliases        map[string]int64 // resolved aliases stay pinned until removed from configuration
	discussions    map[int64]legacyLink
}
type legacyLink struct {
	source  int64
	expires time.Time
}

func newLegacyOwnership(cfg *config.Config, repo *tenantstore.Repository, db *sql.DB, clients func() []*mtproto.Client) *legacyOwnership {
	if !cfg.IsSaaSMode() {
		return nil
	}
	g := &legacyOwnership{requireBinding: !cfg.InPlaceSaaS(), owner: repo.ResolveChatOwner, clients: clients, discussions: map[int64]legacyLink{}}
	g.wiki = func(ctx context.Context, id int64) (bool, error) {
		kind, raw := mtproto.ParseMarkedPeerID(id)
		if kind != mtproto.PeerKindChannel {
			return false, nil
		}
		var one int
		err := db.QueryRowContext(ctx, `SELECT 1 FROM wiki_channels WHERE tenant_id=? AND id=? AND enabled=TRUE LIMIT 1`, tenant.DefaultTenantID, strconv.FormatInt(raw, 10)).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	g.refresh(cfg)
	return g
}

func legacyRef(ref string) (int64, string) {
	raw := strings.TrimSpace(ref)
	low := strings.ToLower(raw)
	for _, p := range []string{"https://t.me/", "http://t.me/", "t.me/", "https://telegram.me/", "http://telegram.me/", "telegram.me/"} {
		if strings.HasPrefix(low, p) {
			raw = raw[len(p):]
			break
		}
	}
	raw = strings.Trim(raw, "/")
	if strings.HasPrefix(raw, "c/") {
		raw = raw[2:]
	}
	if i := strings.IndexByte(raw, '/'); i >= 0 {
		raw = raw[:i]
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n != 0 {
		if n > 0 {
			n = mtproto.ChannelMarkedID(n)
		}
		return n, ""
	}
	alias := tenant.ExtractUsernameAlias(ref)
	if alias == "" || len(alias) > 32 {
		return 0, ""
	}
	for _, c := range alias {
		if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '_' {
			return 0, ""
		}
	}
	return 0, alias
}
func (g *legacyOwnership) refresh(cfg *config.Config) {
	if g == nil {
		return
	}
	ids := map[int64]bool{}
	aliases := map[string]int64{}
	add := func(ref string) {
		id, alias := legacyRef(ref)
		if id < 0 {
			ids[id] = true
		} else if alias != "" {
			aliases[alias] = 0
		}
	}
	for _, c := range cfg.Channels() {
		add(c)
	}
	for c := range cfg.SummarySchedules() {
		add(c)
	}
	for c := range cfg.PollSettings() {
		add(c)
	}
	for c := range cfg.ChannelAutoPollSettings() {
		add(c)
	}
	for c := range cfg.CommentWelcomeSettings().ChannelOverrides {
		add(c)
	}
	if f := cfg.ForwardingConfig(); f.Enabled {
		for _, r := range f.Rules {
			add(r.SourceChannel)
			add(r.TargetChannel)
		}
	}
	if a, err := cfg.AssistantSettings(); err == nil {
		for _, r := range a.Comments {
			if r.Enabled {
				add(r.Channel)
			}
		}
		for _, r := range a.RequiredChannels {
			add(r)
		}
	}
	if gd, err := guard.ParseGuardConfig(cfg.RawSnapshot()); err == nil {
		for id := range gd.Groups {
			add(id)
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for a := range aliases {
		aliases[a] = g.aliases[a]
	}
	g.ids, g.aliases = ids, aliases
}
func (g *legacyOwnership) pin(alias string, id int64) {
	if id >= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if old, ok := g.aliases[alias]; ok && old == 0 {
		g.aliases[alias] = id
	}
}
func (g *legacyOwnership) observe(id int64, username string) {
	if g != nil && id < 0 && username != "" {
		g.pin(strings.ToLower(strings.TrimPrefix(username, "@")), id)
	}
}
func (g *legacyOwnership) explicit(ctx context.Context, id int64) bool {
	g.mu.RLock()
	found := g.ids[id]
	unresolved := make([]string, 0, len(g.aliases))
	for a, n := range g.aliases {
		if n == id {
			found = true
		}
		if n == 0 {
			unresolved = append(unresolved, a)
		}
	}
	g.mu.RUnlock()
	if found {
		return true
	}
	if g.clients != nil {
		for _, client := range g.clients() {
			if client == nil || client.Peers() == nil {
				continue
			}
			for _, a := range unresolved {
				if peer, ok := client.Peers().GetByUsername(a); ok && peer.MarkedID < 0 {
					g.pin(a, peer.MarkedID)
				}
			}
		}
		g.mu.RLock()
		for _, n := range g.aliases {
			if n == id {
				found = true
				break
			}
		}
		g.mu.RUnlock()
	}
	if found {
		return true
	}
	if g.wiki != nil {
		ok, _ := g.wiki(ctx, id)
		return ok
	}
	return false
}
func (g *legacyOwnership) unbound(ctx context.Context, id int64) bool {
	if g == nil || g.requireBinding {
		return false
	}
	if g.explicit(ctx, id) {
		return true
	}
	g.mu.RLock()
	link := g.discussions[id]
	g.mu.RUnlock()
	src := link.source
	if !time.Now().Before(link.expires) {
		return false
	}
	if src == 0 || src == id {
		return false
	}
	// A discussion discovered before its source was reassigned cannot bridge tenants.
	chat, err := g.owner(ctx, src)
	if err == nil {
		return chat.Enabled && chat.TenantID == tenant.DefaultTenantID
	}
	return errors.Is(err, tenantstore.ErrNotFound) && g.explicit(ctx, src)
}
func (g *legacyOwnership) allow(ctx context.Context, id int64) bool {
	if g == nil {
		return true
	}
	if id > 0 {
		return true
	}
	if id == 0 {
		return false
	}
	chat, err := g.owner(ctx, id)
	if err == nil {
		return chat.Enabled && chat.TenantID == tenant.DefaultTenantID
	}
	return errors.Is(err, tenantstore.ErrNotFound) && g.unbound(ctx, id)
}
func (g *legacyOwnership) resolve(ctx context.Context, ref string) (int64, bool) {
	if id, a := legacyRef(ref); id != 0 {
		return id, g.allow(ctx, id)
	} else if a != "" {
		g.mu.RLock()
		pinned := g.aliases[a]
		g.mu.RUnlock()
		if pinned < 0 {
			return pinned, g.allow(ctx, pinned)
		}
		if g.clients == nil {
			return 0, false
		}
		for _, client := range g.clients() {
			if client == nil {
				continue
			}
			if peers := client.Peers(); peers != nil {
				if p, ok := peers.GetByUsername(a); ok && p.MarkedID < 0 {
					g.pin(a, p.MarkedID)
					return p.MarkedID, g.allow(ctx, p.MarkedID)
				}
			}
			if !client.IsConnected() {
				continue
			}
			check, stop := context.WithTimeout(ctx, 4*time.Second)
			info, err := client.ResolveChannel(check, "@"+a)
			stop()
			if err == nil && info != nil && info.MarkedID < 0 {
				g.pin(a, info.MarkedID)
				return info.MarkedID, g.allow(ctx, info.MarkedID)
			}
		}
	}
	return 0, false
}
func (g *legacyOwnership) link(ctx context.Context, source, group int64) {
	if g == nil || source >= 0 || group >= 0 || source == group || !g.allow(ctx, source) {
		return
	}
	g.mu.Lock()
	g.discussions[group] = legacyLink{source: source, expires: time.Now().Add(5 * time.Minute)}
	g.mu.Unlock()
}
func (g *legacyOwnership) observeDiscussion(ctx context.Context, msg *mtproto.IncomingMessage) {
	if g == nil || !msg.IsSupergroup || msg.FwdFrom == nil || msg.FwdFrom.ChannelPost <= 0 || msg.FwdFrom.FromID >= 0 {
		return
	}
	source := msg.FwdFrom.FromID
	g.mu.RLock()
	link := g.discussions[msg.ChatID]
	g.mu.RUnlock()
	if link.source == source && time.Now().Before(link.expires) {
		return
	}
	if !g.allow(ctx, source) || g.clients == nil {
		return
	}
	for _, c := range g.clients() {
		if c == nil || !c.IsConnected() {
			continue
		}
		ref := strconv.FormatInt(source, 10)
		c.ClearLinkedChatCache(ref)
		check, cancel := context.WithTimeout(ctx, 3*time.Second)
		actual, err := c.GetLinkedDiscussionChatID(check, ref)
		cancel()
		if err == nil {
			if actual == msg.ChatID {
				g.link(ctx, source, actual)
			}
			return
		}
	}
}
