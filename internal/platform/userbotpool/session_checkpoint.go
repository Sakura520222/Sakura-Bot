// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package userbotpool

import (
	"bytes"
	"context"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
)

// gotd writes connection changes into memory, sometimes before authentication
// finishes. Only the lease's work goroutine promotes a verified snapshot.
type sessionCheckpoint struct {
	memory session.StorageMemory
	saved  []byte
	save   func(context.Context, []byte) error
}

func newSessionCheckpoint(ctx context.Context, access Access) (*sessionCheckpoint, error) {
	c := &sessionCheckpoint{save: access.persistSession}
	if c.save != nil {
		c.saved = bytes.Clone(access.Session)
	}
	if err := c.memory.StoreSession(ctx, access.Session); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *sessionCheckpoint) verify(ctx context.Context, client *telegram.Client, expected int64, required bool) error {
	return c.verifyAndSave(ctx, func() error { return verifySelf(ctx, client, expected) }, required)
}

func (c *sessionCheckpoint) verifyAndSave(ctx context.Context, verify func() error, required bool) error {
	if c.save == nil {
		if required {
			return verify()
		}
		return nil
	}
	before, err := c.memory.Bytes(nil)
	if err != nil {
		return err
	}
	changed := !bytes.Equal(c.saved, before)
	if !required && !changed {
		return nil
	}
	if err := verify(); err != nil {
		return err
	}
	after, err := c.memory.Bytes(nil)
	if err != nil {
		return err
	}
	// A reconnect can change the bytes during Self. Keep the previous
	// confirmed snapshot until a subsequent check verifies the new one.
	if changed && bytes.Equal(before, after) {
		if err := c.save(ctx, after); err != nil {
			return err
		}
		c.saved = after
	}
	return nil
}

func (c *sessionCheckpoint) bytes() ([]byte, error) {
	if c.save != nil {
		return bytes.Clone(c.saved), nil
	}
	return c.memory.Bytes(nil)
}
