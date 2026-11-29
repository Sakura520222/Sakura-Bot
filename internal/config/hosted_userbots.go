// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package config

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/filelock"
)

const keyHostedUserBots = "SAKURA_HOSTED_USERBOTS"

func (c *Config) HostedUserBotsEnabled() bool {
	if value := c.hostedUserBotsOverride.Load(); value != nil {
		return *value
	}
	return c.Env.GetBoolDef(keyHostedUserBots, false)
}

// SaveHostedUserBots updates the deployment flag and makes it available to the
// next main-Bot run in this process. All other startup settings stay pinned.
func (c *Config) SaveHostedUserBots(ctx context.Context, enabled bool) error {
	if !c.InPlaceSaaS() || c.envPath == "" {
		return errors.New("hosted UserBot deployment is not managed here")
	}
	lock, err := filelock.Acquire(ctx, c.envPath+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	fi, err := os.Lstat(c.envPath)
	if err == nil && !fi.Mode().IsRegular() {
		return errors.New("deployment configuration is not a regular file")
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	raw, err := os.ReadFile(c.envPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	setting := keyHostedUserBots + "=" + strconv.FormatBool(enabled)
	content := string(raw)
	lines := strings.Split(content, "\n")
	found := false
	for i, line := range lines {
		if _, ok := ParseDotEnv(line)[keyHostedUserBots]; !ok {
			continue
		}
		if found {
			return errors.New("duplicate hosted UserBot deployment setting")
		}
		lines[i] = setting
		if strings.HasSuffix(line, "\r") {
			lines[i] += "\r"
		}
		found = true
	}
	if found {
		content = strings.Join(lines, "\n")
	} else {
		newline := "\n"
		if strings.Contains(content, "\r\n") {
			newline = "\r\n"
		}
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += newline
		}
		content += setting + newline
	}
	if content != string(raw) {
		if err := atomicWriteFile(c.envPath, []byte(content), 0o600); err != nil {
			return err
		}
	}
	c.hostedUserBotsOverride.Store(&enabled)
	return nil
}
