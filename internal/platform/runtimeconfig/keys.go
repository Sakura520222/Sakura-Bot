// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package runtimeconfig

import (
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
)

func KeyRing(cfg *config.Config, hosted bool) (*crypto.KeyRing, error) {
	if cfg == nil || cfg.Env == nil {
		return nil, crypto.ErrInvalidKEK
	}
	if key := strings.TrimSpace(cfg.Env.Get(config.KeyMasterKEK)); key != "" {
		return crypto.ParseKEKFromEnv(key)
	}
	if hosted {
		return nil, crypto.ErrInvalidKEK
	}
	seed := "sakura-self-hosted-dev-kek"
	if signing := strings.TrimSpace(cfg.Env.Get(config.KeySessionSigningKey)); signing != "" {
		seed = "sakura-local-kek:" + signing
	} else if token := strings.TrimSpace(cfg.TelegramBotToken()); token != "" {
		seed = "sakura-local-kek:" + token
	}
	return crypto.LocalKeyRing(cfg.DataDirectory(), seed)
}
