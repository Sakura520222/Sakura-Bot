// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/runtimeconfig"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

type OriginalGuardGroupAdoption struct {
	Enabled      int      `json:"enabled"`
	Verified     int      `json:"verified"`
	AlreadyBound int      `json:"already_bound"`
	Unavailable  int      `json:"unavailable"`
	Conflicts    int      `json:"conflicts"`
	Plan         string   `json:"plan_sha256"`
	NewAssets    []string `json:"new_assets,omitempty"`
}

// AdoptOriginalGuardGroups is invoked by the server's migration command. An
// empty expected plan only checks the existing groups and Telegram permissions.
func AdoptOriginalGuardGroups(ctx context.Context, cfg *config.Config, platform *database.PlatformDB, expected string) (OriginalGuardGroupAdoption, error) {
	if !cfg.InPlaceSaaS() || !cfg.UsesDatabaseConfig() {
		return OriginalGuardGroupAdoption{}, errors.New("原群组迁移需要原地 SaaS 模式和数据库运行配置")
	}
	botToken := cfg.TelegramBotToken()
	botID, ok := tg.BotIDFromToken(botToken)
	if !ok {
		return OriginalGuardGroupAdoption{}, errors.New("原主 Bot 配置无效")
	}
	keys, err := runtimeconfig.KeyRing(cfg, true)
	if err != nil {
		return OriginalGuardGroupAdoption{}, err
	}
	detachEnv, err := runtimeconfig.AttachExistingDeploymentEnvironment(ctx, cfg, platform.Scoped(), keys, database.DialectMySQL)
	if err != nil {
		return OriginalGuardGroupAdoption{}, err
	}
	defer detachEnv()
	document := runtimeconfig.New(platform.Scoped(), keys, database.DialectMySQL, nil)
	readGroups := func() ([]int64, error) {
		snapshot, found, err := document.ReadAfter(ctx, 0)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, errors.New("无法读取原实例的运行配置")
		}
		return enabledOriginalGuardGroups(snapshot.Payload)
	}
	groups, err := readGroups()
	if err != nil {
		return OriginalGuardGroupAdoption{}, err
	}
	repo := tenantstore.NewRepository(platform)
	verifier := directBotBindVerifier{api: tg.NewDirectBotAPI(), token: botToken, botID: botID}
	report, candidates, err := planOriginalGuardGroups(ctx, repo, verifier, botID, cfg.AdminIDs(), groups)
	if err != nil || expected == "" {
		return report, err
	}
	if report.Plan != expected {
		return report, errors.New("群组迁移范围已变化，请重新核对")
	}
	current, err := readGroups()
	if err != nil {
		return report, err
	}
	if !slices.Equal(groups, current) {
		return report, errors.New("旧 Guard 的启用群组已变化，请重新核对")
	}
	scope := tenant.DefaultSelfHostedContext("original_guard_group_migration", cfg.Language())
	report.NewAssets, err = repo.BindOriginalGuardGroups(tenant.WithContext(ctx, scope), candidates)
	return report, err
}

func enabledOriginalGuardGroups(raw []byte) ([]int64, error) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, errors.New("原实例运行配置格式无效")
	}
	legacy, err := guard.ParseGuardConfig(root)
	if err != nil {
		return nil, err
	}
	var groups []int64
	for ref, g := range legacy.Groups {
		if !g.Enabled {
			continue
		}
		chatID, err := strconv.ParseInt(ref, 10, 64)
		if err != nil || chatID >= 0 {
			return nil, errors.New("旧 Guard 存在无效的启用群组标识")
		}
		groups = append(groups, chatID)
	}
	slices.Sort(groups)
	return slices.Compact(groups), nil
}

func planOriginalGuardGroups(ctx context.Context, repo *tenantstore.Repository, verifier tenantstore.ChatBindVerifier, botID int64, admins, groups []int64) (OriginalGuardGroupAdoption, []tenantstore.VerifiedOriginalGuardGroup, error) {
	report := OriginalGuardGroupAdoption{Enabled: len(groups)}
	type target struct {
		ChatID int64           `json:"chat_id"`
		Type   tenant.ChatType `json:"type"`
	}
	var verified []target
	var candidates []tenantstore.VerifiedOriginalGuardGroup
	for _, id := range groups {
		current, err := repo.ResolveChatOwner(ctx, id)
		if err != nil && !errors.Is(err, tenantstore.ErrNotFound) {
			return report, nil, err
		}
		if current != nil && (current.TenantID != tenant.DefaultTenantID || current.CommunityID != tenant.DefaultCommunityID ||
			!current.Enabled || (current.ChatType != tenant.ChatTypeGroup && current.ChatType != tenant.ChatTypeSupergroup)) {
			report.Conflicts++
			continue
		}
		group, ok, err := verifyOriginalGuardGroup(ctx, verifier, id, admins)
		if err != nil {
			return report, nil, err
		}
		if !ok {
			report.Unavailable++
			continue
		}
		verified = append(verified, target{id, group.Type})
		report.Verified++
		if current != nil {
			report.AlreadyBound++
			continue
		}
		candidates = append(candidates, tenantstore.VerifiedOriginalGuardGroup{ChatID: id, VerifiedChat: group})
	}
	payload, _ := json.Marshal([]any{tenant.DefaultTenantID, tenant.DefaultCommunityID, botID, verified})
	digest := sha256.Sum256(payload)
	report.Plan = hex.EncodeToString(digest[:])
	return report, candidates, nil
}

func verifyOriginalGuardGroup(ctx context.Context, verifier tenantstore.ChatBindVerifier, id int64, admins []int64) (tenantstore.VerifiedChat, bool, error) {
	for _, admin := range admins {
		if admin <= 0 {
			continue
		}
		chat, err := verifier.VerifyChat(ctx, id, admin)
		if errors.Is(err, tenantstore.ErrNotChatAdmin) {
			continue
		}
		var missing *botRightsRequired
		if errors.Is(err, tenantstore.ErrBotNotReady) || errors.Is(err, tenantstore.ErrInvalidBindChat) || errors.As(err, &missing) {
			return tenantstore.VerifiedChat{}, false, nil
		}
		if err != nil {
			// Third-party HTTP errors can contain the request URL and Bot token.
			return tenantstore.VerifiedChat{}, false, fmt.Errorf("Telegram 群组权限核验失败（%T）", err)
		}
		return chat, chat.Type == tenant.ChatTypeGroup || chat.Type == tenant.ChatTypeSupergroup, nil
	}
	return tenantstore.VerifiedChat{}, false, nil
}
