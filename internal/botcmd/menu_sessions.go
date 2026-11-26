// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botcmd

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/sessions"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// SharedMenuSessions binds pending commands to the original Bot, tenant,
// community, chat and operator. Command arguments can contain private data.
type SharedMenuSessions struct {
	records *sessions.Store
	keys    *crypto.KeyRing
	botID   int64
}

func NewSharedMenuSessions(records *sessions.Store, keys *crypto.KeyRing, botID int64) *SharedMenuSessions {
	return &SharedMenuSessions{records: records, keys: keys, botID: botID}
}

func (s *SharedMenuSessions) scope(ctx context.Context, actor menuActor) (context.Context, string, crypto.AADScope) {
	tc, ok := tenant.FromContext(ctx)
	if !ok {
		tc = tenant.DefaultSelfHostedContext("bot:main", "")
		ctx = tenant.WithContext(ctx, tc)
	}
	community := tc.CommunityID
	if tc.TenantID == tenant.DefaultTenantID && community == "" {
		community = tenant.DefaultCommunityID
	}
	key := fmt.Sprintf("%d:%s:%d", s.botID, community, actor.chat)
	return ctx, key, crypto.AADScope{TenantID: tc.TenantID, ResourceType: sessions.KindMainBotMenu,
		ResourceID: fmt.Sprintf("%s:%d", key, actor.user)}
}

func (s *SharedMenuSessions) save(ctx context.Context, actor menuActor, pending menuRun) error {
	payload, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	ctx, key, aad := s.scope(ctx, actor)
	ctx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	ciphertext, err := s.keys.EncryptString(string(payload), aad)
	if err != nil {
		return err
	}
	_, err = s.records.Put(ctx, sessions.KindMainBotMenu, actor.user, key, ciphertext, time.Until(pending.Expires))
	return err
}

func (s *SharedMenuSessions) take(ctx context.Context, actor menuActor, accepts func(menuRun) bool) (menuRun, bool, error) {
	ctx, key, aad := s.scope(ctx, actor)
	ctx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	var claimed menuRun
	accepted := false
	err := s.records.UpdateMySQL(ctx, sessions.KindMainBotMenu, actor.user, key, false,
		func(raw json.RawMessage) (json.RawMessage, time.Time, error) {
			var sealed string
			if err := json.Unmarshal(raw, &sealed); err != nil {
				return nil, time.Time{}, err
			}
			payload, err := s.keys.DecryptString(sealed, aad)
			if err != nil {
				return nil, time.Time{}, err
			}
			var pending menuRun
			if err := json.Unmarshal([]byte(payload), &pending); err != nil {
				return nil, time.Time{}, err
			}
			if !pending.Expires.After(time.Now()) {
				return nil, time.Time{}, nil
			}
			if !accepts(pending) {
				return raw, pending.Expires, nil
			}
			claimed, accepted = pending, true
			return nil, time.Time{}, nil
		})
	if err != nil {
		return menuRun{}, false, err
	}
	return claimed, accepted, nil
}

func (r *Router) saveMenu(ctx context.Context, actor menuActor, pending menuRun, newPanel bool) error {
	if r.deps.SharedMenus != nil {
		return r.deps.SharedMenus.save(ctx, actor, pending)
	}
	r.menuMu.Lock()
	defer r.menuMu.Unlock()
	if newPanel {
		now := time.Now()
		for key, old := range r.menuRuns {
			if !old.Expires.After(now) {
				if old.FSM {
					r.states.Cancel(key.user)
				}
				delete(r.menuRuns, key)
			}
		}
		if r.menuRuns[actor].FSM {
			r.states.Cancel(actor.user)
		}
	}
	r.menuRuns[actor] = pending
	return nil
}

func (r *Router) takeMenu(ctx context.Context, actor menuActor, accepts func(menuRun) bool) (menuRun, bool, error) {
	if r.deps.SharedMenus != nil {
		return r.deps.SharedMenus.take(ctx, actor, accepts)
	}
	r.menuMu.Lock()
	defer r.menuMu.Unlock()
	run, ok := r.menuRuns[actor]
	if !ok || !run.Expires.After(time.Now()) || !accepts(run) {
		return menuRun{}, false, nil
	}
	delete(r.menuRuns, actor)
	return run, true, nil
}
