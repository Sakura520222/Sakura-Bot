// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-telegram/bot/models"
)

var (
	errAppealBotIdentity   = errors.New("managed appeal bot identity unavailable")
	errAppealBotUpdates    = errors.New("managed appeal bot updates unavailable")
	errAppealBotGeneration = errors.New("managed appeal bot generation changed")
)

func (b managedBotBinding) appealUpdatesReady() bool {
	return b.accountID == "" || b.appealUpdatesVersion >= 1
}

func (s *Server) managedAppealReady() bool {
	return s.deps.DB != nil && s.deps.DB.DB != nil && s.deps.ManagedGuard != nil &&
		s.deps.BusinessRoles != nil && s.tenantRepo != nil && s.deps.DirectBotAPI != nil
}

func (s *Server) managedAppealBot(ctx context.Context, assetID string) (managedBotBinding, error) {
	binding, err := s.managedChatBotBinding(ctx, assetID, true)
	if err != nil {
		return managedBotBinding{}, err
	}
	id, ok := tg.BotIDFromToken(binding.token)
	if !ok || binding.id != 0 && binding.id != id {
		return managedBotBinding{}, errAppealBotIdentity
	}
	if binding.id == 0 || binding.username == "" {
		user, err := s.deps.DirectBotAPI.GetMe(ctx, binding.token)
		if err != nil {
			return managedBotBinding{}, err
		}
		if user == nil || !user.IsBot || user.ID != id {
			return managedBotBinding{}, errAppealBotIdentity
		}
		binding.id, binding.username = user.ID, user.Username
	}
	return binding, nil
}

// RunManagedAppeals services the durable Web review queue. DB leases let another
// worker recover a review after interruption without relying on the HTTP request.
func (s *Server) RunManagedAppeals(ctx context.Context) error {
	if !s.managedAppealReady() {
		return nil
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := s.runManagedAppealBatch(ctx); err != nil && ctx.Err() == nil {
			s.logger.Warn("managed appeal review queue unavailable", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

func (s *Server) runManagedAppealBatch(ctx context.Context) error {
	due, err := managedguard.DueAppealReviews(ctx, s.deps.DB.PlatformDB(), 16)
	if err != nil {
		return err
	}
	for _, item := range due {
		if ctx.Err() != nil {
			break
		}
		work, cancel := context.WithTimeout(tenant.WithContext(ctx, tenant.Context{
			TenantID: item.TenantID, CommunityID: item.CommunityID,
		}), 35*time.Second)
		err := s.executeManagedAppeal(work, item.AssetID, item.AppealID, item.ReviewID, item.CommunityID, item.BotID)
		cancel()
		if err != nil && ctx.Err() == nil {
			s.logger.Warn("managed appeal review will retry", "review_id", item.ReviewID, "err", err)
		}
	}
	return nil
}

func (s *Server) executeManagedAppeal(ctx context.Context, assetID, appealID, reviewID, communityID string, botID int64) error {
	chat, err := s.tenantRepo.GetManagedChat(ctx, assetID)
	if errors.Is(err, tenantstore.ErrNotFound) || err == nil && (chat.CommunityID != communityID ||
		!chat.Enabled || chat.ChatType != tenant.ChatTypeSupergroup || s.legacyAppealChat(chat)) {
		return nil
	}
	if err != nil {
		return err
	}
	claim, err := s.deps.ManagedGuard.ClaimAppealReview(ctx, *chat, appealID, reviewID, botID)
	if errors.Is(err, managedguard.ErrAppealState) {
		return nil
	}
	if err != nil {
		return err
	}
	tc, _ := tenant.RequireContext(ctx)
	tc.ActorID = claim.Actor
	ctx = tenant.WithContext(ctx, tc)
	var binding managedBotBinding
	var bindingErr error
	armed := false
	if !claim.DispatchUnconfirmed {
		binding, bindingErr = s.managedAppealBot(ctx, chat.ID)
		if claim.Action == "approve" && bindingErr == nil && binding.id == claim.Bot {
			if err := s.deps.ManagedGuard.ArmAppealUnban(ctx, *chat, claim); err != nil {
				if errors.Is(err, managedguard.ErrAppealState) || errors.Is(err, managedguard.ErrAsset) {
					return nil
				}
				return err
			}
			armed = true
		}
	}
	possiblyApplied := false
	_, err = s.deps.ManagedGuard.ApplyAppealReview(ctx, *chat, claim, func(ctx context.Context, tx *database.TenantTx, appeal managedguard.Appeal) (string, error) {
		if claim.DispatchUnconfirmed {
			return "telegram_unban_unconfirmed", nil
		}
		if bindingErr != nil {
			switch {
			case errors.Is(bindingErr, errAppealBotIdentity), errors.Is(bindingErr, botingress.ErrCustomInactive),
				errors.Is(bindingErr, botingress.ErrCustomUnavailable),
				errors.Is(bindingErr, billing.ErrEntitlementExceeded), errors.Is(bindingErr, billing.ErrSubscriptionReadOnly):
				return "bot_inactive", nil
			}
			return managedAppealBotAPIResult(bindingErr, "bot_inactive")
		}
		if binding.id != claim.Bot {
			return "bot_changed", nil
		}
		current, err := s.currentAppealBot(ctx, tx, *chat, binding)
		if errors.Is(err, errAppealBotUpdates) {
			return "bot_updates_unavailable", nil
		}
		if errors.Is(err, botingress.ErrCustomInactive) {
			return "bot_inactive", nil
		}
		if err != nil {
			return "", err
		}
		if !current {
			return "bot_changed", nil
		}
		allowed, err := s.deps.BusinessRoles.AuthorizeMember(ctx, tx, chat.CommunityID, rbac.PermGuardModerate, "")
		if err != nil {
			return "", err
		}
		if !allowed {
			return "permission_revoked", nil
		}
		actor, err := managedguard.LockLinkedTelegramActor(ctx, tx, claim.Actor, database.DialectMySQL)
		if err != nil {
			return "", err
		}
		if actor <= 0 || actor != claim.TelegramActor || actor == appeal.User {
			return "permission_revoked", nil
		}
		outcome, sent, err := s.applyManagedAppeal(ctx, chat.TelegramChatID, binding, claim, appeal)
		possiblyApplied = sent
		return outcome, err
	})
	if err != nil && armed && !possiblyApplied {
		// A timed-out read or an explicit FloodWait leaves no mutation to recover.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		disarmErr := s.deps.ManagedGuard.DisarmAppealUnban(cleanup, *chat, claim)
		cancel()
		if disarmErr != nil && !errors.Is(disarmErr, managedguard.ErrAppealState) && !errors.Is(disarmErr, managedguard.ErrAsset) {
			return errors.Join(err, disarmErr)
		}
	}
	if errors.Is(err, managedguard.ErrAppealState) || errors.Is(err, managedguard.ErrAsset) {
		return nil
	}
	return err
}

// Recheck the assignment and credential generation on the review transaction
// after resolving credentials. Looking up tokens here would take a second DB connection.
func (s *Server) currentAppealBot(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, binding managedBotBinding) (bool, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT account_id FROM custom_bot_chat_bindings
		WHERE tenant_id=? AND managed_chat_id=? FOR SHARE`, chat.TenantID, chat.ID)
	if err != nil {
		return false, err
	}
	var account string
	if err := row.Scan(&account); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if account != binding.accountID {
		return false, nil
	}
	if account == "" {
		return binding.token == s.botToken(), nil
	}
	row, err = tx.QueryRowContext(ctx, `SELECT bot_id,generation,status,appeal_updates_v FROM tenant_custom_bots
		WHERE tenant_id=? AND id=? FOR SHARE`, chat.TenantID, account)
	if err != nil {
		return false, err
	}
	var id, generation int64
	var status string
	var updatesVersion int
	err = row.Scan(&id, &generation, &status, &updatesVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if id != binding.id {
		return false, nil
	}
	if status != "active" {
		return false, botingress.ErrCustomInactive
	}
	if updatesVersion < 1 {
		return false, errAppealBotUpdates
	}
	if generation != binding.generation {
		return false, errAppealBotGeneration
	}
	return true, nil
}

func (s *Server) checkManagedAppealTelegram(ctx context.Context, chatID int64, binding managedBotBinding, claim managedguard.AppealReview, appeal managedguard.Appeal) (string, error) {
	api := s.deps.DirectBotAPI
	bot, err := api.GetChatMember(ctx, binding.token, chatID, binding.id)
	if err != nil {
		return managedAppealBotAPIResult(err, "bot_permission_revoked")
	}
	if !appealAdministrator(bot, binding.id, true, claim.Action == "approve") {
		return "bot_permission_revoked", nil
	}
	reviewer, err := api.GetChatMember(ctx, binding.token, chatID, claim.TelegramActor)
	if err != nil {
		return managedAppealBotAPIResult(err, "permission_revoked")
	}
	if !appealAdministrator(reviewer, claim.TelegramActor, false, claim.Action == "approve") {
		return "permission_revoked", nil
	}
	member, err := api.GetChatMember(ctx, binding.token, chatID, appeal.User)
	if err != nil {
		return managedAppealBotAPIResult(err, "telegram_ban_unavailable")
	}
	if member == nil || member.Type == "" || member.Type == models.ChatMemberTypeBanned &&
		(member.Banned == nil || member.Banned.User == nil || member.Banned.User.ID != appeal.User) {
		return "telegram_ban_unavailable", nil
	}
	if !appealBanMatches(member, appeal, time.Now().Unix()) {
		return "ban_changed", nil
	}
	return "", nil
}

func (s *Server) applyManagedAppeal(ctx context.Context, chatID int64, binding managedBotBinding, claim managedguard.AppealReview, appeal managedguard.Appeal) (string, bool, error) {
	outcome, err := s.checkManagedAppealTelegram(ctx, chatID, binding, claim, appeal)
	if err != nil || outcome != "" || claim.Action != "approve" {
		return outcome, false, err
	}
	mutationCtx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		// Leave the surrounding transaction time to record an unconfirmed response.
		cutoff := deadline.Add(-3 * time.Second)
		if time.Until(cutoff) <= 0 {
			return "", false, context.DeadlineExceeded
		}
		var cancel context.CancelFunc
		mutationCtx, cancel = context.WithDeadline(ctx, cutoff)
		defer cancel()
	}
	var unbanned bool
	err = s.deps.DirectBotAPI.CallMethodOnce(mutationCtx, binding.token, "unbanChatMember", map[string]any{
		"chat_id": chatID, "user_id": appeal.User, "only_if_banned": true,
	}, &unbanned)
	if err != nil {
		var limited *tg.RetryAfterError
		if errors.As(err, &limited) {
			return "", false, err
		}
		if result, retry := managedAppealBotAPIResult(err, "telegram_unban_failed"); retry == nil {
			return result, false, nil
		}
		return "telegram_unban_unconfirmed", true, nil
	}
	if !unbanned {
		return "telegram_unban_unconfirmed", true, nil
	}
	return "", true, nil
}

func managedAppealBotAPIResult(err error, result string) (string, error) {
	var network *tg.NetworkAPIError
	if errors.As(err, &network) {
		return "", err
	}
	var permanent *tg.BotAPIError
	if errors.As(err, &permanent) && permanent.Cause == nil &&
		(permanent.ErrorCode == 400 || permanent.ErrorCode == 401 || permanent.ErrorCode == 403) {
		return result, nil
	}
	return "", err
}

func appealAdministrator(member *models.ChatMember, id int64, bot, restrict bool) bool {
	if member == nil {
		return false
	}
	switch member.Type {
	case models.ChatMemberTypeOwner:
		return member.Owner != nil && member.Owner.User != nil && member.Owner.User.ID == id && member.Owner.User.IsBot == bot
	case models.ChatMemberTypeAdministrator:
		admin := member.Administrator
		return admin != nil && admin.User.ID == id && admin.User.IsBot == bot && (!restrict || admin.CanRestrictMembers)
	default:
		return false
	}
}

func appealBanMatches(member *models.ChatMember, appeal managedguard.Appeal, now int64) bool {
	return member != nil && member.Type == models.ChatMemberTypeBanned && member.Banned != nil &&
		member.Banned.User != nil && member.Banned.User.ID == appeal.User && !member.Banned.User.IsBot &&
		int64(member.Banned.UntilDate) == appeal.BanUntil && (appeal.BanUntil == 0 || appeal.BanUntil > now)
}
