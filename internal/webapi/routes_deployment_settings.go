// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/runtimeconfig"
)

const deploymentSettingsPath = "/api/v1/admin/deployment-settings"

func (s *Server) handleDeploymentSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, ok := UserFromContext(r.Context())
	if !ok || !user.IsPlatformOwner {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "需要平台所有者权限", nil)
		return
	}
	cfg := s.deps.Config
	enabled := cfg.DeploymentEnvironmentEnabled()
	read, save, activate := cfg.GetDeploymentSettings, cfg.SaveDeploymentSettings, cfg.ActivateDeploymentSettings
	target := "deployment"
	switch r.URL.Query().Get("scope") {
	case "":
	case "merchant":
		enabled = cfg.MerchantEnvironmentEnabled()
		read, save, activate = cfg.GetMerchantSettings, cfg.SaveMerchantSettings, cfg.ActivateMerchantSettings
		target = "merchant"
	default:
		deploymentSettingsError(w, config.ErrDeploymentEnvironmentInput)
		return
	}
	if !enabled {
		writeV1Error(w, http.StatusNotFound, "DEPLOYMENT_SETTINGS_UNAVAILABLE", "此部署由启动环境提供配置", nil)
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodPut {
		var input struct {
			Version int64              `json:"version"`
			Changes map[string]*string `json:"changes"`
		}
		if readJSONStrict(r, &input, 32<<10) != nil {
			deploymentSettingsError(w, config.ErrDeploymentEnvironmentInput)
			return
		}
		if err := save(ctx, input.Version, input.Changes); err != nil {
			deploymentSettingsError(w, err)
			return
		}
		s.recordAudit(r, "deployment.settings.save", target, "version="+strconv.FormatInt(input.Version, 10), true, "已保存部署配置", 0)
	}
	if r.Method == http.MethodPost {
		if s.deps.TriggerRestart == nil {
			writeV1Error(w, http.StatusConflict, "DEPLOYMENT_RESTART_UNAVAILABLE", "此服务由部署编排器负责重启", nil)
			return
		}
		var input struct {
			Version int64 `json:"version"`
		}
		if readJSONStrict(r, &input, 512) != nil {
			deploymentSettingsError(w, config.ErrDeploymentEnvironmentInput)
			return
		}
		activeVersion, err := activate(ctx, input.Version)
		if err != nil {
			deploymentSettingsError(w, err)
			return
		}
		s.recordAudit(r, "deployment.settings.apply", target, "version="+strconv.FormatInt(input.Version, 10), true, "已申请应用部署配置", 0)
		writeV1OK(w, http.StatusAccepted, map[string]int64{"active_version": activeVersion}, "")
		s.deps.TriggerRestart(config.ApplyDeploymentEnvironment)
		return
	}
	state, err := read(ctx)
	if err != nil {
		deploymentSettingsError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, struct {
		config.DeploymentSettings
		CanApply bool `json:"can_apply"`
	}{state, s.deps.TriggerRestart != nil}, "")
}

func deploymentSettingsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, config.ErrDeploymentEnvironmentInput):
		writeV1Error(w, http.StatusBadRequest, "INVALID_DEPLOYMENT_SETTINGS", "部署配置的字段、格式或版本无效", nil)
	case errors.Is(err, runtimeconfig.ErrConfigVersion):
		writeV1Error(w, http.StatusConflict, "DEPLOYMENT_SETTINGS_CHANGED", "配置已更新，请刷新后再保存", nil)
	default:
		writeV1Error(w, http.StatusServiceUnavailable, "DEPLOYMENT_SETTINGS_FAILED", "暂时无法处理部署配置", nil)
	}
}
