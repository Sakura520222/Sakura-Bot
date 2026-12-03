// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-telegram/bot/models"
	"golang.org/x/sync/errgroup"
)

func (r *Runtime) Distribution() *distribution.Store                 { return r.distribution }
func (r *Runtime) UseSmartDistribution(rewrite distribution.Rewrite) { r.smartRewrite = rewrite }

func channelAdmin(m *models.ChatMember, bot int64, post bool) bool {
	if m == nil {
		return false
	}
	if m.Type == models.ChatMemberTypeOwner {
		return m.Owner != nil && m.Owner.User != nil && m.Owner.User.ID == bot
	}
	return m.Type == models.ChatMemberTypeAdministrator && m.Administrator != nil && m.Administrator.User.ID == bot && (!post || m.Administrator.CanPostMessages)
}

var ErrProtectedChannel = errors.New("protected source channel")
var ErrDistributionRights = errors.New("insufficient Bot channel rights")

func (r *Runtime) CheckDistribution(ctx context.Context, source, target int64) error {
	return r.checkDistribution(ctx, source, target, false)
}

func (r *Runtime) CheckDistributionTarget(ctx context.Context, target int64) error {
	m, err := r.api.GetChatMember(ctx, r.token, target, r.botID)
	if err != nil {
		return err
	}
	if !channelAdmin(m, r.botID, true) {
		return ErrDistributionRights
	}
	return nil
}

var ErrNativeCollectorRights = errors.New("UserBot cannot publish in the target channel")

func (r *Runtime) CheckNativeCollectorTarget(ctx context.Context, target, user int64) error {
	member, err := r.api.GetChatMember(ctx, r.token, target, user)
	var apiErr *tg.BotAPIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode == 400 || apiErr.ErrorCode == 403) {
		return ErrNativeCollectorRights
	}
	if err != nil {
		return err
	}
	if !channelAdmin(member, user, true) {
		return ErrNativeCollectorRights
	}
	return nil
}

func (r *Runtime) ResolveDistributionSource(ctx context.Context, name string) (distribution.ExternalSource, error) {
	if name == "" || distribution.PublicChannelUsername(name) != name {
		return distribution.ExternalSource{}, distribution.ErrRule
	}
	chat, err := r.api.GetChat(ctx, r.token, "@"+name)
	if err != nil {
		return distribution.ExternalSource{}, err
	}
	if chat == nil || chat.Type != models.ChatTypeChannel || chat.ID >= 0 {
		return distribution.ExternalSource{}, distribution.ErrMissing
	}
	if chat.HasProtectedContent {
		return distribution.ExternalSource{}, ErrProtectedChannel
	}
	if current := distribution.PublicChannelUsername(chat.Username); current != "" {
		name = current
	}
	return distribution.ExternalSource{ChatID: chat.ID, Username: name, Title: chat.Title}, nil
}

func (r *Runtime) checkRuleDistribution(ctx context.Context, rule distribution.Rule, deleted bool) error {
	if rule.External == nil {
		return r.checkDistribution(ctx, rule.SourceChat, rule.TargetChat, deleted && rule.Delete == "delete")
	}
	if !deleted {
		confirmed, err := r.ResolveDistributionSource(ctx, rule.External.Username)
		if err != nil {
			return err
		}
		if confirmed.ChatID != rule.SourceChat {
			return ErrDistributionRights
		}
	}
	return r.CheckDistributionTarget(ctx, rule.TargetChat)
}

func (r *Runtime) checkDistribution(ctx context.Context, source, target int64, removing bool) error {
	_, err := r.checkDistributionAccess(ctx, source, target, removing)
	return err
}
func (r *Runtime) checkDistributionAccess(ctx context.Context, source, target int64, removing bool) (string, error) {
	chat, err := r.api.GetChat(ctx, r.token, source)
	if err != nil {
		return "", err
	}
	if chat == nil || chat.ID != source || chat.Type != models.ChatTypeChannel {
		return "", ErrDistributionRights
	}
	if chat.HasProtectedContent && !removing {
		return "", ErrProtectedChannel
	}
	for _, id := range []int64{source, target} {
		m, err := r.api.GetChatMember(ctx, r.token, id, r.botID)
		if err != nil {
			return "", err
		}
		if !channelAdmin(m, r.botID, id == target) {
			return "", ErrDistributionRights
		}
	}
	return chat.Username, nil
}
func (r *Runtime) RunDistribution(ctx context.Context) error {
	return r.runDistribution(ctx, r.distribution.Claim)
}

func (r *Runtime) RunOriginalDistribution(ctx context.Context) error {
	if r.distribution == nil {
		return nil
	}
	workers, work := errgroup.WithContext(ctx)
	for range 2 {
		workers.Go(func() error { return r.runDistribution(work, r.distribution.ClaimOriginal) })
	}
	if r.originalMedia != nil {
		workers.Go(func() error { return r.runDistribution(work, r.distribution.ClaimOriginalWithoutMediaRelay) })
	}
	return workers.Wait()
}

func (r *Runtime) runDistribution(ctx context.Context, claim func(context.Context, int64) (*distribution.Batch, error)) error {
	if r.distribution == nil {
		return nil
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		worked, err := r.processDistribution(ctx, claim)
		delay := time.Second
		if err != nil && ctx.Err() == nil {
			r.logger.Warn("频道分发稍后重试")
		} else if worked {
			delay = 100 * time.Millisecond
		}
		timer.Reset(delay)
	}
}

func (r *Runtime) ProcessDistribution(ctx context.Context) (bool, error) {
	return r.processDistribution(ctx, r.distribution.Claim)
}

func (r *Runtime) processDistribution(ctx context.Context, claim func(context.Context, int64) (*distribution.Batch, error)) (bool, error) {
	b, err := claim(ctx, r.botID)
	if err != nil || b == nil {
		return false, err
	}
	work, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	pre := distribution.Outcome{}
	m := b.Items[0]
	originalMedia := r.originalMedia != nil && b.UsesOriginalMediaRelay()
	var sourceMedia []distribution.Mapping
	if originalMedia {
		sourceMedia = slices.Clone(b.Items)
	}
	if !m.Deleted && m.Desired.Kind == "" {
		pre = distribution.Outcome{Status: "blocked", Code: "protected_content"}
	}
	if pre.Status == "" && b.Rule.ExternalNative() && !m.Deleted {
		pre = distribution.Outcome{Status: "blocked", Code: "native_edit_unsupported"}
	}
	smart := b.Rule.Mode == "smart" && !m.Deleted
	review := b.Rule.RequiresReview() && !m.Deleted
	if pre.Status == "" {
		pre = b.FilterSource()
	}
	if pre.Status == "" && !smart {
		pre = b.PrepareOutput()
	}
	var assets map[int64]mediaassets.Asset
	if pre.Status == "" && !originalMedia && b.Rule.External != nil && !m.Deleted && (m.Desired.Kind != "text" || len(b.Items) > 1) {
		assets, pre = r.prepareExternalAssets(work, *b)
	}
	if pre.Status == "" && review && b.Publish && b.Rule.External == nil {
		pre = r.reviewPublicationAvailable(*b)
	}
	if pre.Status == "" && !smart && !review {
		pre = r.reserveDistribution(work, *b)
	}
	if pre.Status == "" {
		if err := r.checkRuleDistribution(work, b.Rule, m.Deleted); err != nil {
			pre = distributionRightsOutcome(err, m.Attempts)
		}
	}
	if pre.Status == "" && smart {
		pre = r.prepareSmart(ctx, b)
		if pre.Status == "" {
			pre = b.PrepareOutput()
		}
	}
	if pre.Status == "" && review {
		ready, err := r.distribution.PrepareReview(ctx, *b)
		if err != nil || !ready {
			return true, err
		}
	}
	if pre.Status == "" && (smart || review) {
		sendCtx, stop := context.WithTimeout(ctx, 8*time.Second)
		pre = r.reserveDistribution(sendCtx, *b)
		stop()
	}
	var uploaded map[int64]string
	if pre.Status == "" && originalMedia {
		uploaded, pre = r.prepareOriginalMedia(ctx, *b, sourceMedia)
	}
	if pre.Code == "telegram_429" {
		if err := r.floodWait(ctx, b.Rule.TargetChat, pre.Delay); err != nil {
			return true, err
		}
	}
	// Dispatch owns its own short operation deadline. An unavailable rate
	// limiter or expired preflight may still be recorded on the parent context.
	var flood time.Duration
	err = r.distribution.Dispatch(ctx, *b, pre, func(c context.Context, current distribution.Batch) distribution.Outcome {
		timeout := 8 * time.Second
		if len(assets) > 0 {
			timeout = 2 * time.Minute
		}
		call, stop := context.WithTimeout(c, timeout)
		defer stop()
		if (current.Rule.Mode == "smart" || current.Rule.External != nil) && !current.Items[0].Deleted {
			if err := r.checkRuleDistribution(call, current.Rule, false); err != nil {
				out := distributionRightsOutcome(err, m.Attempts)
				if out.Code == "telegram_429" {
					flood = out.Delay
				}
				return out
			}
		}
		var out distribution.Outcome
		if current.Rule.External != nil && !current.Items[0].Deleted && (current.Items[0].Desired.Kind != "text" || len(current.Items) > 1) {
			out = r.deliverExternalMedia(call, current, assets, uploaded)
		} else {
			out = r.deliver(call, current)
		}
		if out.Code == "telegram_429" {
			flood = out.Delay
		}
		return out
	})
	if err == nil && flood > 0 {
		err = r.floodWait(ctx, b.Rule.TargetChat, flood)
	}
	return true, err
}
func (r *Runtime) reserveDistribution(ctx context.Context, b distribution.Batch) distribution.Outcome {
	wait, err := r.reserveSend(ctx, b.Rule.Tenant, b.Rule.TargetChat, ratelimit.PriorityBackground, len(b.Items))
	if err != nil {
		return distribution.Outcome{Status: "pending", Delay: time.Second, CountFailure: true, Code: "limiter_unavailable"}
	}
	if wait > 0 {
		return distribution.Outcome{Status: "pending", Delay: wait, Code: "rate_limit"}
	}
	return distribution.Outcome{}
}

func distError(err error, unsafeSend bool, attempts int) distribution.Outcome {
	var flood *tg.RetryAfterError
	if errors.As(err, &flood) {
		return distribution.Outcome{Status: "pending", Code: "telegram_429", Delay: max(time.Second, time.Duration(min(86400, flood.RetryAfter)*float64(time.Second))), CountFailure: true}
	}
	var api *tg.BotAPIError
	var netErr *tg.NetworkAPIError
	if !errors.As(err, &netErr) && errors.As(err, &api) && api.ErrorCode >= 400 && api.ErrorCode < 500 {
		return distribution.Outcome{Status: "blocked", Code: "telegram_rejected"}
	}
	if unsafeSend {
		return distribution.Outcome{Status: "unknown", Code: "unconfirmed_send"}
	}
	return distribution.Outcome{Status: "pending", Code: "telegram_unavailable", Delay: time.Second << min(attempts, 7), CountFailure: true}
}
func (r *Runtime) deliver(ctx context.Context, b distribution.Batch) distribution.Outcome {
	m := b.Items[0]
	rule := b.Rule
	if b.Publish {
		if len(m.Desired.Rich) != 0 && rule.Mode != "native" {
			return r.publishRichDistribution(ctx, b)
		}
		if rule.External != nil {
			return r.publishDistributionText(ctx, b)
		}
		if rule.Mode == "smart" || b.OutputTransformed || rule.Mode == "copy" && rule.RequiresReview() {
			return r.publishPreparedCopy(ctx, b)
		}
		method := "copyMessage"
		if rule.Mode == "native" {
			if rule.RequiresReview() {
				if out := r.verifyReviewedNativeSource(ctx, b); out.Status != "" {
					return out
				}
			}
			method = "forwardMessage"
		}
		args := map[string]any{"from_chat_id": rule.SourceChat, "chat_id": rule.TargetChat}
		var ids []int64
		if m.Album != "" {
			method += "s"
			src := make([]int64, len(b.Items))
			for j, x := range b.Items {
				src[j] = x.SourceID
			}
			args["message_ids"] = src
			var result []struct {
				ID int64 `json:"message_id"`
			}
			if err := r.api.CallMethodOnce(ctx, r.token, method, args, &result); err != nil {
				return distError(err, true, m.Attempts)
			}
			for _, x := range result {
				ids = append(ids, x.ID)
			}
		} else {
			args["message_id"] = m.SourceID
			if rule.Mode == "copy" && b.ReplyTarget > 0 {
				args["reply_parameters"] = map[string]any{"message_id": b.ReplyTarget, "allow_sending_without_reply": true}
			}
			var res struct {
				ID int64 `json:"message_id"`
			}
			if err := r.api.CallMethodOnce(ctx, r.token, method, args, &res); err != nil {
				return distError(err, true, m.Attempts)
			}
			ids = []int64{res.ID}
		}
		return distribution.Outcome{Status: "sent", IDs: ids}
	}
	if m.TargetID == 0 {
		return distribution.Outcome{Status: "removed"}
	}
	if rule.ExternalNative() && m.Deleted && rule.Delete == "mark" {
		return r.markNativeForward(ctx, rule, m)
	}
	args := map[string]any{"chat_id": rule.TargetChat, "message_id": m.TargetID}
	c := m.Desired
	method := ""
	status := "sent"
	if m.Deleted {
		switch rule.Delete {
		case "keep":
			return distribution.Outcome{Status: "retained"}
		case "delete":
			method = "deleteMessage"
			status = "removed"
		default:
			var fits bool
			c, fits = distribution.MarkDeleted(m.Applied, rule.Locale)
			if !fits {
				return distribution.Outcome{Status: "blocked", Code: "marker_too_long"}
			}
			status = "marked"
		}
	}
	if method == "" && len(c.Rich) != 0 {
		if r.targetReader != nil {
			if outcome := r.verifyDistributionTarget(ctx, rule, m, c, status); outcome.Status != "" {
				return outcome
			}
		}
		return r.editRichDistribution(ctx, rule.TargetChat, m, c, status)
	}
	if method == "" {
		switch {
		case c.Kind == "text" && m.Applied.Kind == "text":
			method = "editMessageText"
			args["text"] = c.Text
			args["entities"] = c.Entities
		case c.Kind != "text" && c.Kind == m.Applied.Kind && c.Media.Unique == m.Applied.Media.Unique && c.Media.File != "" &&
			c.Spoiler == m.Applied.Spoiler && c.Kind != "sticker" && c.Kind != "video_note":
			method = "editMessageCaption"
			args["caption"] = c.Text
			args["caption_entities"] = c.Entities
			if c.SupportsCaptionPresentation() {
				args["show_caption_above_media"] = c.CaptionAbove
			}
		case !m.Deleted && m.Applied.Kind != "text" && c.Media.File != "" && (c.Kind == "photo" || c.Kind == "video" || c.Kind == "document" || c.Kind == "audio" || c.Kind == "animation"):
			method = "editMessageMedia"
			media := map[string]any{"type": c.Kind, "media": c.Media.File, "caption": c.Text, "caption_entities": c.Entities}
			if c.SupportsCaptionPresentation() {
				media["has_spoiler"] = c.Spoiler
				media["show_caption_above_media"] = c.CaptionAbove
			}
			args["media"] = media
		default:
			return distribution.Outcome{Status: "blocked", Code: "unsupported_edit"}
		}
	}
	if r.targetReader != nil {
		if outcome := r.verifyDistributionTarget(ctx, rule, m, c, status); outcome.Status != "" {
			return outcome
		}
	}
	var response json.RawMessage
	if err := r.api.CallMethodOnce(ctx, r.token, method, args, &response); err != nil {
		var api *tg.BadRequestError
		if errors.As(err, &api) {
			desc := strings.ToLower(api.Description)
			if method == "deleteMessage" && strings.Contains(desc, "message to delete not found") {
				return distribution.Outcome{Status: "removed"}
			}
			if method != "deleteMessage" && strings.Contains(desc, "message is not modified") {
				return distribution.Outcome{Status: status, Applied: []distribution.Content{c}}
			}
		}
		return distError(err, false, m.Attempts)
	}
	if len(response) == 0 || string(response) == "false" || string(response) == "null" {
		return distribution.Outcome{Status: "pending", Code: "invalid_receipt", CountFailure: true, Delay: time.Second}
	}
	return distribution.Outcome{Status: status, Applied: []distribution.Content{c}}
}

func (r *Runtime) markNativeForward(ctx context.Context, rule distribution.Rule, m distribution.Mapping) distribution.Outcome {
	// Verify the forwarded post without treating it as an existing annotation.
	if r.targetReader != nil {
		if out := r.verifyDistributionTarget(ctx, rule, m, distribution.Content{}, "marked"); out.Status != "" {
			return out
		}
	}
	args := map[string]any{
		"chat_id": rule.TargetChat, "text": distribution.DeletedSourceNotice(rule.Locale), "disable_notification": true,
		"reply_parameters": map[string]any{"message_id": m.TargetID, "allow_sending_without_reply": false},
	}
	var raw json.RawMessage
	if err := r.api.CallMethodOnce(ctx, r.token, "sendMessage", args, &raw); err != nil {
		var bad *tg.BadRequestError
		if errors.As(err, &bad) && strings.Contains(strings.ToLower(bad.Description), "message to be replied not found") {
			return distribution.Outcome{Status: "conflict", Code: distribution.TargetRemoved}
		}
		return distError(err, true, m.Attempts)
	}
	receipt, ok := distribution.DecodeReceipt(raw, rule.TargetChat)
	if !ok || receipt.ID == m.TargetID || receipt.ReplyTo != m.TargetID {
		return distribution.Outcome{Status: "unknown", Code: "partial_or_missing_receipt"}
	}
	return distribution.Outcome{Status: "marked"}
}

func (r *Runtime) publishDistributionText(ctx context.Context, b distribution.Batch) distribution.Outcome {
	m := b.Items[0]
	args := map[string]any{
		"chat_id": b.Rule.TargetChat, "text": m.Desired.Text, "entities": m.Desired.Entities,
		"link_preview_options": map[string]bool{"is_disabled": true},
	}
	if b.ReplyTarget > 0 {
		args["reply_parameters"] = map[string]any{"message_id": b.ReplyTarget, "allow_sending_without_reply": true}
	}
	var res struct {
		ID int64 `json:"message_id"`
	}
	if err := r.api.CallMethodOnce(ctx, r.token, "sendMessage", args, &res); err != nil {
		return distError(err, true, m.Attempts)
	}
	return distribution.Outcome{Status: "sent", IDs: []int64{res.ID}}
}
