package config

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

const KeyQABotTransport = "QA_BOT_TRANSPORT"
const QAWebhookPath = "/webhooks/telegram/bot/assistant"

var qaSecret = regexp.MustCompile("^[A-Za-z0-9_-]{1,256}$")

func (c *Config) QAUsesWebhook() bool {
	return c != nil && c.Env != nil && strings.EqualFold(strings.TrimSpace(c.Env.Get(KeyQABotTransport)), "webhook")
}
func (c *Config) ValidateQATransport() error {
	mode := strings.ToLower(strings.TrimSpace(c.Env.Get(KeyQABotTransport)))
	if mode != "" && mode != "polling" && mode != "webhook" {
		return errors.New("QA_BOT_TRANSPORT must be polling or webhook")
	}
	if !c.QAUsesWebhook() {
		return nil
	}
	if !c.IsSaaSMode() || !c.QABotExternal() || !c.QABotEnabled() || c.QABotToken() == "" {
		return errors.New("shared QA webhook requires SaaS, external QA_BOT_EXEC_MODE and enabled QA_BOT_TOKEN")
	}
	if other := strings.TrimSpace(c.Env.Get("HOSTED_ASSISTANT_BOT_TOKEN")); other != "" && other != c.QABotToken() {
		return errors.New("shared QA webhook accepts only the existing QA identity as the hosted assistant")
	}
	secret := strings.TrimSpace(c.Env.Get("ASSISTANT_WEBHOOK_SECRET"))
	if !qaSecret.MatchString(secret) || secret == c.TelegramWebhookSecret() {
		return errors.New("shared QA webhook requires a distinct ASSISTANT_WEBHOOK_SECRET")
	}
	endpoint := strings.TrimSpace(c.Env.Get("ASSISTANT_WEBHOOK_PUBLIC_URL"))
	u, e := url.Parse(endpoint)
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.EscapedPath() != QAWebhookPath {
		return errors.New("shared QA webhook requires an HTTPS ASSISTANT_WEBHOOK_PUBLIC_URL ending in " + QAWebhookPath)
	}
	if key := c.InternalServiceSecret(); key == "" || key == secret || key == c.QABotToken() || key == c.TelegramBotToken() {
		return errors.New("shared QA consumer requires an independent INTERNAL_SERVICE_SECRET for its Wiki bridges")
	}
	return nil
}
