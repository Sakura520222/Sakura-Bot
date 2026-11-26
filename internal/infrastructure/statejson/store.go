// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
// Package statejson defines the transactional boundary for the legacy summary
// and poll documents used by the default tenant.
package statejson

type Store interface {
	Read() ([]byte, error)
	Change(func([]byte) ([]byte, bool, error)) error
}
