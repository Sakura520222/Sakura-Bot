// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package edgeclient

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/edgerelay"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
	"github.com/gotd/td/tgerr"
)

var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)

type Agent struct {
	Wire     *Wire
	Vault    *Vault
	Telegram userbotpool.Transport
}

func (a Agent) hello(ctx context.Context) error {
	p := &a.Vault.Profile
	i, e := a.Wire.hello(ctx, p.Key, p.Generation)
	if e != nil {
		return e
	}
	if i.TelegramID != p.TelegramID || i.State != "active" {
		return errors.New("confirm the device fingerprint in the console first")
	}
	return nil
}
func (a Agent) connect(ctx context.Context) error {
	if e := a.Wire.recoverKey(ctx, a.Vault); e != nil {
		return e
	}
	return a.hello(ctx)
}

func (a Agent) Login(ctx context.Context, d userbotpool.Dialog) error {
	if e := a.connect(ctx); e != nil {
		return e
	}
	p := &a.Vault.Profile
	if len(p.Session) > 0 {
		return errors.New("a Telegram session is already stored; use a separate state file or unlink first")
	}
	d.Guard = a.hello
	d.Accept = func(c context.Context, data []byte) error {
		if e := a.hello(c); e != nil {
			return e
		}
		p.Session = append([]byte(nil), data...)
		return a.Vault.Save()
	}
	login, cancel := context.WithTimeout(ctx, userbotpool.LoginTTL)
	defer cancel()
	return a.Telegram.Login(login, p.TelegramID, d)
}
func (a Agent) Allow(chat int64, days int, link string) error {
	k, _ := mtproto.ParseMarkedPeerID(chat)
	if k != mtproto.PeerKindChannel || days < 1 || days > 365 {
		return edgerelay.ErrInput
	}
	if _, e := userbotpool.LocalHistoryJob(1, 1, 0, link); e != nil {
		return e
	}
	prior := a.Vault.Profile.Allowed[chat]
	prior.MaxDays = days
	if link != "" {
		prior.Invite = link
		prior.Peer = userbotpool.Peer{}
	}
	a.Vault.Profile.Allowed[chat] = prior
	return a.Vault.Save()
}

func historyLookbackAllowed(w edgerelay.Work, days int, now time.Time) bool {
	if days < 1 || days > 365 || w.Since <= 0 || w.Since > now.Unix() || w.CreatedMS < 0 {
		return false
	}
	lookback := time.Duration(days) * 24 * time.Hour
	if w.CreatedMS == 0 {
		// Older servers do not include creation time. Keep their original local cutoff.
		return w.Since >= now.Add(-lookback-edgerelay.ClockSkew).Unix()
	}
	created := time.UnixMilli(w.CreatedMS)
	age := now.Sub(created)
	if age < -edgerelay.ClockSkew || age >= edgerelay.HistoryJobTTL+edgerelay.ClockSkew {
		return false
	}
	// The job's historical window stays fixed across lease renewals and device restarts.
	return w.Since < created.Unix() && w.Since >= created.Add(-lookback).Unix()
}

func (a Agent) Step(ctx context.Context, instance string) (bool, error) {
	p := &a.Vault.Profile
	if len(p.Session) == 0 {
		return false, errors.New("authorize the local Telegram account first")
	}
	var reply struct {
		Work *edgerelay.Work `json:"work"`
	}
	e := a.Wire.call(ctx, "poll", struct {
		Instance string `json:"instance"`
	}{instance}, &reply, p.Key, p.Generation)
	if e != nil {
		return false, e
	}
	if reply.Work == nil {
		return a.stepForward(ctx, instance)
	}
	w := *reply.Work
	if !edgerelay.ID.MatchString(w.ID) || !edgerelay.ID.MatchString(w.Fence) || !edgerelay.ID.MatchString(w.Community) || !edgerelay.ID.MatchString(w.Asset) || w.Limit < 1 || w.Limit > userbotpool.PageSize || w.Offset < 0 || w.Since <= 0 {
		return true, edgerelay.ErrInput
	}
	l := edgerelay.Lease{Job: w.ID, Instance: instance, Fence: w.Fence}
	fail := func(reason string, wait int64) error {
		return a.Wire.call(ctx, "fail", struct {
			edgerelay.Lease
			Reason string `json:"reason"`
			Wait   int64  `json:"wait_seconds"`
		}{l, reason, wait}, nil, p.Key, p.Generation)
	}
	allow, ok := p.Allowed[w.Chat]
	kind, rawID := mtproto.ParseMarkedPeerID(w.Chat)
	if !ok || kind != mtproto.PeerKindChannel || !historyLookbackAllowed(w, allow.MaxDays, time.Now()) {
		return true, fail("local_not_allowed", 0)
	}
	j, e := userbotpool.LocalHistoryJob(w.Since, w.Limit, w.Offset, allow.Invite)
	if e != nil {
		return true, e
	}
	ch := tenant.ManagedChat{ID: w.Asset, CommunityID: w.Community, TelegramChatID: w.Chat, Enabled: true, ChatType: tenant.ChatTypeChannel}
	if usernamePattern.MatchString(w.Username) {
		ch.Username = w.Username
	}
	call, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	guard := func(c context.Context) error {
		var ack struct {
			Until int64 `json:"lease_until"`
		}
		err := a.Wire.call(c, "guard", l, &ack, p.Key, p.Generation)
		if err != nil {
			cancel(err)
		}
		return err
	}
	if err := guard(call); err != nil {
		return true, err
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		timer := time.NewTicker(edgerelay.LeaseTTL / 3)
		defer timer.Stop()
		for {
			select {
			case <-call.Done():
				return
			case <-timer.C:
				if guard(call) != nil {
					return
				}
			}
		}
	}()
	page, updated, e := a.Telegram.Read(call, userbotpool.Access{Session: p.Session, Expected: p.TelegramID, Guard: guard}, ch, allow.Peer, j)
	guardFailure := context.Cause(call)
	cancel(nil)
	<-finished
	if guardFailure != nil {
		// An unavailable relay is not a Telegram source failure. The next
		// poll can resume this lease and its unchanged history cursor.
		return true, guardFailure
	}
	if e != nil {
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		if flood, ok := tgerr.AsFloodWait(e); ok {
			return true, fail("flood_wait", int64(max(time.Second, flood).Seconds())+1)
		}
		if errors.Is(e, userbotpool.ErrProtected) {
			return true, fail("access_denied", 0)
		}
		if errors.Is(e, userbotpool.ErrReauth) || errors.Is(e, userbotpool.ErrMismatch) {
			_ = fail("session_expired", 0)
			clear(p.Session)
			p.Session = nil
			_ = a.Vault.Save()
			return true, errors.New("local Telegram authorization expired")
		}
		var api *APIError
		if errors.As(e, &api) {
			return true, e
		}
		return true, fail("unavailable", 0)
	}
	if page.Peer.ID != rawID || page.Peer.Hash == 0 || len(updated) == 0 {
		return true, edgerelay.ErrInput
	}
	// The invite, access hash and Telegram session are local-only. Network messages
	// below are constructed from the four permitted normalized text fields.
	allow.Peer = page.Peer
	allow.Invite = ""
	p.Allowed[w.Chat] = allow
	p.Session = updated
	if e = a.Vault.Save(); e != nil {
		return true, e
	}
	out := edgerelay.Report{Lease: l, Previous: j.Offset, Seen: page.Seen, Offset: page.Offset, Done: page.Done, Messages: []edgerelay.Message{}}
	for _, m := range page.Items {
		if !m.Deleted && m.Text != "" {
			out.Messages = append(out.Messages, edgerelay.Message{ID: m.MessageID, Date: m.PublishedAt, Edited: m.ChangedAt, Text: m.Text})
		}
	}
	return true, a.Wire.call(ctx, "page", out, nil, p.Key, p.Generation)
}
func (a Agent) Run(ctx context.Context, once bool) error {
	for delay := time.Second; ; delay = min(2*delay, 10*time.Second) {
		err := a.connect(ctx)
		if err == nil {
			break
		}
		if !once && ctx.Err() != nil {
			return nil
		}
		if once || !retryableRelayStartup(err) {
			return err
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
	instance := database.NewUUIDv7Hex()
	if once {
		_, err := a.Step(ctx, instance)
		return err
	}
	var nextWatch time.Time
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		if !time.Now().Before(nextWatch) {
			err := a.runForwardUpdates(ctx, instance)
			if ctx.Err() != nil {
				return nil
			}
			if err != nil && a.fatalRunError(err) {
				return err
			}
			nextWatch = time.Now().Add(forwardWatchRefresh)
		}
		delay, err := a.stepDelay(ctx, instance)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		timer.Reset(delay)
	}
}

func (a Agent) fatalRunError(err error) bool {
	var api *APIError
	return len(a.Vault.Profile.Session) == 0 ||
		errors.As(err, &api) && (api.Status == 401 || api.Status == 403 && api.Code != "EDGE_DENIED")
}

func (a Agent) stepDelay(ctx context.Context, instance string) (time.Duration, error) {
	worked, err := a.Step(ctx, instance)
	if err != nil {
		if ctx.Err() != nil || a.fatalRunError(err) {
			return 0, err
		}
		return 10 * time.Second, nil
	}
	if worked {
		return time.Second, nil
	}
	return 3 * time.Second, nil
}

var ErrLocalUnlinked = errors.New("local Telegram session and device state removed; confirm cloud revocation in the console")

func (a Agent) Unlink(ctx context.Context) error {
	if e := a.Wire.recoverKey(ctx, a.Vault); e != nil {
		var api *APIError
		if !errors.As(e, &api) || api.Status != 401 {
			return e
		}
	}
	p := &a.Vault.Profile
	e := a.Wire.call(ctx, "unlink", struct{}{}, nil, p.Key, p.Generation)
	var api *APIError
	if e != nil && (!errors.As(e, &api) || api.Status != 401) {
		return e
	}
	confirmed := e == nil
	if len(p.Session) > 0 {
		e = a.Telegram.Logout(ctx, userbotpool.Access{Session: p.Session, Expected: p.TelegramID, Guard: func(c context.Context) error { return c.Err() }})
		if e != nil && !errors.Is(e, userbotpool.ErrReauth) {
			return errors.New("relay disconnected; check Telegram Settings → Devices before removing the local state")
		}
	}
	if err := a.Vault.Forget(); err != nil {
		return err
	}
	if !confirmed {
		return ErrLocalUnlinked
	}
	return nil
}
