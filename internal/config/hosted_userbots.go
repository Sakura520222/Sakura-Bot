// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"strconv"
)

const keyHostedUserBots = "SAKURA_HOSTED_USERBOTS"

func (c *Config) HostedUserBotsEnabled() bool {
	return c != nil && c.Env != nil && c.Env.GetBoolDef(keyHostedUserBots, false)
}

func (c *Config) SaveHostedUserBots(ctx context.Context, enabled bool) error {
	value := strconv.FormatBool(enabled)
	return c.changeDeploymentEnvironment(ctx, 0, func(record *deploymentEnvironmentRecord) (bool, error) {
		if record.Active[keyHostedUserBots] == value {
			return false, nil
		}
		record.Active[keyHostedUserBots] = value
		record.Settings[keyHostedUserBots] = value
		record.ActiveVersion++
		return true, nil
	})
}
