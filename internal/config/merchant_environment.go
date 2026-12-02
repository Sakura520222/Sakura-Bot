// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	stripeSecretKey      = "STRIPE_SECRET_KEY"
	stripeSigningSecret  = "STRIPE_WEBHOOK_SECRET"
	stripeReturnURL      = "STRIPE_RETURN_URL"
	paddleAPIKey         = "PADDLE_API_KEY"
	paddleSigningSecret  = "PADDLE_WEBHOOK_SECRET"
	paddleProductID      = "PADDLE_PRODUCT_ID"
	paddleCheckoutURL    = "PADDLE_CHECKOUT_URL"
	paddleEnvironment    = "PADDLE_ENVIRONMENT"
	telegramStarsPrices  = "TELEGRAM_STARS_PLAN_PRICES"
	telegramStarsSupport = "TELEGRAM_STARS_SUPPORT_TEXT"
)

var (
	merchantPaddleProduct = regexp.MustCompile(`^pro_[a-z0-9]{26}$`)
	merchantStarsPlan     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	merchantFields        = map[string]deploymentField{
		stripeSecretKey:      {kind: "text", secret: true, validate: validMerchantSecret},
		stripeSigningSecret:  {kind: "text", secret: true, validate: validMerchantSecret},
		stripeReturnURL:      {kind: "url", validate: func(v string) bool { return validMerchantHTTPS(v, true) }},
		paddleAPIKey:         {kind: "text", secret: true, validate: validMerchantSecret},
		paddleSigningSecret:  {kind: "text", secret: true, validate: validMerchantSecret},
		paddleProductID:      {kind: "text", validate: merchantPaddleProduct.MatchString},
		paddleCheckoutURL:    {kind: "url", validate: func(v string) bool { return validMerchantHTTPS(v, false) }},
		paddleEnvironment:    {kind: "enum", validate: func(v string) bool { return v == "live" || v == "sandbox" }},
		telegramStarsPrices:  {kind: "json", validate: validMerchantStarsPrices},
		telegramStarsSupport: {kind: "text", validate: validMerchantStarsSupport},
	}
)

// AttachMerchantEnvironment reads the independent payment snapshot. Keeping its
// namespace separate lets older installations continue using their boot file.
func (c *Config) AttachMerchantEnvironment(ctx context.Context, repo DeploymentEnvironmentRepository) (func(), error) {
	binding, err := c.loadEnvironment(ctx, repo, merchantFields)
	if err != nil {
		return nil, err
	}
	c.Env.merchant.Store(binding)
	return func() { c.Env.merchant.CompareAndSwap(binding, nil) }, nil
}

func (c *Config) merchantEnvironment() *deploymentEnvironment {
	if c == nil || c.Env == nil {
		return nil
	}
	return c.Env.merchant.Load()
}

func (c *Config) MerchantEnvironmentEnabled() bool {
	return c.merchantEnvironment() != nil
}

func (c *Config) GetMerchantSettings(ctx context.Context) (DeploymentSettings, error) {
	return c.merchantEnvironment().settings(ctx)
}

func (c *Config) SaveMerchantSettings(ctx context.Context, version int64, changes map[string]*string) error {
	return c.merchantEnvironment().save(ctx, version, changes)
}

func (c *Config) ActivateMerchantSettings(ctx context.Context, version int64) (int64, error) {
	return c.merchantEnvironment().activate(ctx, version, validateMerchantActivation)
}

func validMerchantSecret(value string) bool {
	return value != "" && len(value) <= 4096 && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\r\n\x00")
}

func validMerchantHTTPS(value string, allowQuery bool) bool {
	u, err := url.ParseRequestURI(value)
	return err == nil && len(value) <= 2048 && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.Fragment == "" && !strings.Contains(value, "#") && (allowQuery || u.RawQuery == "" && !u.ForceQuery)
}

func validMerchantStarsSupport(value string) bool {
	return utf8.ValidString(value) && strings.TrimSpace(value) != "" && len(strings.TrimSpace(value)) <= 2000 && !strings.ContainsRune(value, '\x00')
}

func validMerchantStarsPrices(value string) bool {
	var prices map[string]map[string]int64
	if len(value) > 16<<10 || json.Unmarshal([]byte(value), &prices) != nil || len(prices) == 0 {
		return false
	}
	for code, terms := range prices {
		if code == "free" || !merchantStarsPlan.MatchString(code) || len(terms) == 0 {
			return false
		}
		for months, amount := range terms {
			if months != "1" && months != "12" || amount < 1 || amount > 1_000_000 {
				return false
			}
		}
	}
	return true
}

func validateMerchantActivation(record deploymentEnvironmentRecord) error {
	for _, provider := range []struct {
		name     string
		required []string
		optional []string
	}{
		{name: "Stripe", required: []string{stripeSecretKey, stripeSigningSecret, stripeReturnURL}},
		{name: "Paddle", required: []string{paddleAPIKey, paddleSigningSecret, paddleProductID, paddleCheckoutURL}, optional: []string{paddleEnvironment}},
	} {
		changed, configured := false, false
		for _, key := range provider.required {
			changed = changed || record.Settings[key] != record.Active[key]
			configured = configured || strings.TrimSpace(record.Settings[key]) != ""
		}
		for _, key := range provider.optional {
			changed = changed || record.Settings[key] != record.Active[key]
		}
		if !changed || !configured {
			continue
		}
		for _, key := range provider.required {
			if !merchantFields[key].valid(record.Settings[key]) {
				return fmt.Errorf("%w: %s requires a valid %s", ErrDeploymentEnvironmentInput, provider.name, key)
			}
		}
		for _, key := range provider.optional {
			if value := record.Settings[key]; value != "" && !merchantFields[key].valid(value) {
				return fmt.Errorf("%w: %s requires a valid %s", ErrDeploymentEnvironmentInput, provider.name, key)
			}
		}
	}
	prices, support := record.Settings[telegramStarsPrices], record.Settings[telegramStarsSupport]
	if prices == record.Active[telegramStarsPrices] && support == record.Active[telegramStarsSupport] {
		return nil
	}
	if prices != "" && !merchantFields[telegramStarsPrices].valid(prices) {
		return fmt.Errorf("%w: Telegram Stars requires a valid %s", ErrDeploymentEnvironmentInput, telegramStarsPrices)
	}
	if (prices != "" || support != "") && !merchantFields[telegramStarsSupport].valid(support) {
		return fmt.Errorf("%w: Telegram Stars requires a valid %s", ErrDeploymentEnvironmentInput, telegramStarsSupport)
	}
	return nil
}
