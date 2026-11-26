package config

import (
	"errors"
	"strings"
)

func (c *Config) ValidateMainTransport() error {
	if c == nil || c.Env == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(c.Env.Get("SAKURA_MAIN_TRANSPORT"))) {
	case "", "mtproto":
		return nil
	case "webhook":
		if c.IsSaaSMode() {
			return nil
		}
	}
	return errors.New("invalid SAKURA_MAIN_TRANSPORT: use mtproto or explicitly select webhook in SaaS")
}
