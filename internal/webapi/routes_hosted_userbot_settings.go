// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"net/http"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
)

const hostedUserBotSettingsPath = "/api/v1/admin/telegram/userbots/settings"

type hostedUserBotSettings struct {
	Editable bool `json:"editable"`
	Enabled  bool `json:"enabled"`
	Running  bool `json:"running"`
}

func (s *Server) handleHostedUserBotSettings(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok || !user.IsPlatformOwner {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "仅平台管理员可调整云端 UserBot 部署设置", nil)
		return
	}
	cfg := s.deps.Config
	state := hostedUserBotSettings{Editable: cfg.DeploymentEnvironmentEnabled() && s.deps.TriggerRestart != nil, Running: s.deps.HostedUserBots != nil}
	if cfg != nil {
		state.Enabled = cfg.HostedUserBotsEnabled()
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		writeV1OK(w, http.StatusOK, state, "")
		return
	}
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", "GET, HEAD, PUT")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !state.Editable {
		writeV1Error(w, http.StatusConflict, "HOSTED_USERBOTS_MANAGED_BY_DEPLOYMENT", "此部署的云端 UserBot 由部署配置管理", nil)
		return
	}
	var input struct {
		Enabled *bool `json:"enabled"`
	}
	if readJSONStrict(r, &input, 1024) != nil || input.Enabled == nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_HOSTED_USERBOTS_SETTING", "请指定云端 UserBot 是否启用", nil)
		return
	}
	enabled := *input.Enabled
	if enabled && !state.Running {
		if _, err := userbotpool.TelegramFromConfig(cfg); err != nil {
			writeV1Error(w, http.StatusConflict, "HOSTED_USERBOTS_TELEGRAM_APP_REQUIRED", "请先配置 Telegram API ID 和 API Hash", nil)
			return
		}
		if _, err := crypto.ParseKEKFromEnv(cfg.Env.Get(config.KeyMasterKEK)); err != nil {
			writeV1Error(w, http.StatusConflict, "HOSTED_USERBOTS_KEK_REQUIRED", "请先配置云端 UserBot 的加密密钥", nil)
			return
		}
	}
	if err := cfg.SaveHostedUserBots(r.Context(), enabled); err != nil {
		writeV1Error(w, http.StatusServiceUnavailable, "HOSTED_USERBOTS_SAVE_FAILED", "保存云端 UserBot 部署设置失败", nil)
		return
	}
	changed := state.Enabled != enabled
	if changed {
		s.recordAudit(r, "hosted_userbots.settings", "deployment", "enabled="+strconv.FormatBool(enabled), true, "已保存云端 UserBot 部署设置", 0)
		state.Enabled = enabled
	}
	writeV1OK(w, http.StatusOK, state, "")
	if changed || state.Running != enabled {
		s.deps.TriggerRestart(config.ApplyDeploymentEnvironment)
	}
}
