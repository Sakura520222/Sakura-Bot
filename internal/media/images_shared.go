// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package media

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/sessions"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const imageExpiryNotice = time.Minute

type sharedImages struct {
	records *sessions.Store
	keys    *crypto.KeyRing
	prefix  string
}

func NewSharedStore(ttl time.Duration, records *sessions.Store, keys *crypto.KeyRing, botID int64) *Store {
	s := NewStore(ttl)
	s.shared = &sharedImages{records: records, keys: keys, prefix: fmt.Sprintf("qa:%d:", botID)}
	return s
}

type imageClaim struct {
	ID       string    `json:"id"`
	Until    time.Time `json:"until"`
	Consumed bool      `json:"consumed"`
}
type imageSnapshot struct {
	Pending        []Ref       `json:"pending,omitempty"`
	Active         []Ref       `json:"active,omitempty"`
	Session        string      `json:"session,omitempty"`
	Claim          *imageClaim `json:"claim,omitempty"`
	ExpiredAt      time.Time   `json:"expired_at,omitempty"`
	ExpiredPending bool        `json:"expired_pending,omitempty"`
}

type imageBinding struct {
	tenantID, key string
	actor         int64
}

func (b *sharedImages) bind(ctx context.Context, scope Scope) (context.Context, imageBinding, error) {
	t, ok := tenant.FromContext(ctx)
	if !ok {
		// Unscoped calls are the compatibility path for the original QA account.
		t = tenant.Context{TenantID: tenant.DefaultTenantID}
		ctx = tenant.WithContext(ctx, t)
	}
	if scope.UserID <= 0 || scope.ChatID == 0 {
		return ctx, imageBinding{}, InputError("图片会话未识别。")
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", scope.ChatID, scope.Thread)))
	return ctx, imageBinding{tenantID: t.TenantID, key: fmt.Sprintf("%s%x", b.prefix, sum), actor: scope.UserID}, nil
}
func (k imageBinding) sealScope() crypto.AADScope {
	return crypto.AADScope{TenantID: k.tenantID, ResourceType: sessions.KindImageContext, ResourceID: fmt.Sprintf("%s:%d", k.key, k.actor)}
}

func (snapshot *imageSnapshot) view(scope Scope, ttl time.Duration, now time.Time) *Store {
	// Reuse the in-memory transitions for this one locked, persisted scope.
	s := NewStore(ttl)
	s.now = func() time.Time { return now }
	if snapshot.Claim != nil && !snapshot.Claim.Until.After(now) {
		if snapshot.Claim.Consumed && len(snapshot.Pending) == 0 {
			snapshot.Pending = snapshot.Active
		}
		snapshot.Claim = nil
	}
	if len(snapshot.Pending)+len(snapshot.Active) > 0 || snapshot.Claim != nil {
		s.states[scope] = &state{pending: snapshot.Pending, active: snapshot.Active, session: snapshot.Session, busy: snapshot.Claim != nil}
	}
	if !snapshot.ExpiredAt.IsZero() {
		s.expired[scope] = expiry{at: snapshot.ExpiredAt, pending: snapshot.ExpiredPending}
	}
	s.cleanupLocked()
	return s
}

func (snapshot imageSnapshot) retention(view *Store, scope Scope) (time.Time, imageSnapshot) {
	next := imageSnapshot{Claim: snapshot.Claim}
	var expires time.Time
	if st := view.states[scope]; st != nil {
		next.Pending, next.Active, next.Session = st.pending, st.active, st.session
		for _, refs := range [][]Ref{st.pending, st.active} {
			for _, r := range refs {
				if until := r.Created.Add(view.ttl + imageExpiryNotice); until.After(expires) {
					expires = until
				}
			}
		}
	}
	if e, ok := view.expired[scope]; ok {
		next.ExpiredAt, next.ExpiredPending = e.at, e.pending
		if until := e.at.Add(imageExpiryNotice); until.After(expires) {
			expires = until
		}
	}
	if next.Claim != nil && next.Claim.Until.After(expires) {
		expires = next.Claim.Until.Add(imageExpiryNotice)
	}
	return expires, next
}

// change serializes changes to a single tenant, Bot, user and Telegram chat
// thread. No conversation text or image bytes are stored here.
func (b *sharedImages) change(ctx context.Context, scope Scope, create bool, ttl time.Duration, now time.Time,
	op func(imageBinding, *imageSnapshot, *Store) error) error {
	scoped, binding, err := b.bind(ctx, scope)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(scoped, 3*time.Second)
	defer cancel()
	var outcome error
	err = b.records.UpdateMySQL(ctx, sessions.KindImageContext, binding.actor, binding.key, create,
		func(payload json.RawMessage) (json.RawMessage, time.Time, error) {
			var snapshot imageSnapshot
			if payload != nil {
				var sealed string
				if err := json.Unmarshal(payload, &sealed); err != nil {
					return nil, time.Time{}, err
				}
				raw, err := b.keys.DecryptString(sealed, binding.sealScope())
				if err != nil {
					return nil, time.Time{}, err
				}
				if err := json.Unmarshal([]byte(raw), &snapshot); err != nil {
					return nil, time.Time{}, err
				}
			}
			view := snapshot.view(scope, ttl, now)
			outcome = op(binding, &snapshot, view)
			var expected InputError
			if outcome != nil && !errors.As(outcome, &expected) {
				return nil, time.Time{}, outcome
			}
			expiresAt, next := snapshot.retention(view, scope)
			if expiresAt.IsZero() {
				return nil, time.Time{}, nil
			}
			raw, err := json.Marshal(next)
			if err != nil {
				return nil, time.Time{}, err
			}
			sealed, err := b.keys.EncryptString(string(raw), binding.sealScope())
			if err != nil {
				return nil, time.Time{}, err
			}
			encoded, err := json.Marshal(sealed)
			return encoded, expiresAt, err
		})
	if err != nil {
		return err
	}
	return outcome
}

func (b *sharedImages) add(ctx context.Context, scope Scope, ref Ref, ttl time.Duration, now time.Time) (added, first bool, err error) {
	err = b.change(ctx, scope, true, ttl, now, func(_ imageBinding, _ *imageSnapshot, view *Store) error {
		var e error
		added, first, e = view.Add(scope, ref)
		return e
	})
	if err != nil {
		return false, false, err
	}
	return added, first, nil
}

func (b *sharedImages) begin(ctx context.Context, scope Scope, session, query string, reply bool, ttl time.Duration, now time.Time) (lease *Lease, err error) {
	until := now.Add(ttl)
	if deadline, ok := ctx.Deadline(); ok {
		if !deadline.After(now) {
			return nil, context.DeadlineExceeded
		}
		until = deadline.Add(5 * time.Second)
	}
	err = b.change(ctx, scope, false, ttl, now, func(k imageBinding, snapshot *imageSnapshot, view *Store) error {
		var e error
		lease, e = view.Begin(scope, session, query, reply)
		if lease != nil {
			snapshot.Claim = &imageClaim{ID: database.NewUUIDv7Hex(), Until: until, Consumed: lease.consumed}
			lease.tenantID, lease.claimID = k.tenantID, snapshot.Claim.ID
			lease.state = nil
		}
		return e
	})
	if err != nil {
		return nil, err
	}
	return lease, nil
}

func (b *sharedImages) finish(ctx context.Context, lease *Lease, success bool, ttl time.Duration, now time.Time) error {
	return b.change(context.WithoutCancel(ctx), lease.scope, false, ttl, now,
		func(k imageBinding, snapshot *imageSnapshot, view *Store) error {
			if k.tenantID != lease.tenantID {
				return tenant.ErrCrossTenantAccess
			}
			if snapshot.Claim == nil || snapshot.Claim.ID != lease.claimID {
				return nil
			}
			st := view.states[lease.scope]
			if st != nil {
				view.Finish(&Lease{scope: lease.scope, state: st, Refs: lease.Refs, consumed: snapshot.Claim.Consumed}, success)
			}
			snapshot.Claim = nil
			return nil
		})
}
func (b *sharedImages) clear(ctx context.Context, scope Scope) error {
	ctx, key, err := b.bind(ctx, scope)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return b.records.Delete(ctx, sessions.KindImageContext, key.actor, key.key)
}
func (b *sharedImages) clearUser(userID int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tenant.DefaultTenantID})
	return b.records.DeleteActorSessions(ctx, sessions.KindImageContext, userID, b.prefix)
}
