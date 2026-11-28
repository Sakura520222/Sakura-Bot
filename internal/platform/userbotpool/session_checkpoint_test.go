// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package userbotpool

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestSessionCheckpointKeepsOnlyVerifiedSnapshots(t *testing.T) {
	ctx := t.Context()
	var writes []string
	var writeErr error
	c, err := newSessionCheckpoint(ctx, Access{
		Session: []byte("initial"),
		persistSession: func(_ context.Context, b []byte) error {
			if writeErr != nil {
				return writeErr
			}
			writes = append(writes, string(b))
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := func(expected string) {
		t.Helper()
		got, err := c.bytes()
		if err != nil || string(got) != expected {
			t.Fatal("wrong confirmed session checkpoint")
		}
	}
	store := func(data string) {
		t.Helper()
		if err := c.memory.StoreSession(ctx, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	store("unconfirmed")
	if err := c.verifyAndSave(ctx, func() error { return ErrMismatch }, false); !errors.Is(err, ErrMismatch) {
		t.Fatalf("mismatched identity: %v", err)
	}
	want("initial")
	if err := c.verifyAndSave(ctx, func() error {
		store("reconnected")
		return nil
	}, false); err != nil {
		t.Fatal(err)
	}
	want("initial")
	if len(writes) != 0 {
		t.Fatal("session changed during verification was saved")
	}
	if err := c.verifyAndSave(ctx, func() error { return nil }, false); err != nil {
		t.Fatal(err)
	}
	want("reconnected")
	if err := c.verifyAndSave(ctx, func() error {
		t.Fatal("unchanged session required a new identity lookup")
		return nil
	}, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(writes, []string{"reconnected"}) {
		t.Fatal("confirmed session was not saved exactly once")
	}
	writeErr = ErrLease
	store("expired-lease")
	if err := c.verifyAndSave(ctx, func() error { return nil }, false); !errors.Is(err, ErrLease) {
		t.Fatalf("stale lease: %v", err)
	}
	want("reconnected")
}
