// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package botingress

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-telegram/bot/models"
)

const (
	appealStart     = "appeal_start"
	appealSubmit    = "appeal_submit"
	appealBanChange = "appeal_ban_change"
)

var managedAppealAssetID = regexp.MustCompile(`^[0-9a-f]{32}$`)

type appealMediaFile struct {
	ID string `json:"file_id"`
}

type appealMedia struct {
	Photos    []appealMediaFile `json:"photo"`
	Document  appealMediaFile   `json:"document"`
	Video     appealMediaFile   `json:"video"`
	Audio     appealMediaFile   `json:"audio"`
	Voice     appealMediaFile   `json:"voice"`
	Animation appealMediaFile   `json:"animation"`
	VideoNote appealMediaFile   `json:"video_note"`
	Sticker   appealMediaFile   `json:"sticker"`
}

func managedAppealStartAsset(text string) string {
	parts := strings.Fields(text)
	if len(parts) != 2 || parts[0] != "/start" {
		return ""
	}
	id, found := strings.CutPrefix(parts[1], managedguard.ManagedAppealStartPrefix)
	if !found || !managedAppealAssetID.MatchString(id) {
		return ""
	}
	return id
}

func validAppealPrivateMessage(m *message) bool {
	return m != nil && m.ID > 0 && m.EditDate == 0 && m.Chat.Type == "private" && m.Chat.ID > 0 &&
		m.From != nil && !m.From.Bot && m.From.ID == m.Chat.ID && m.ViaBot == nil && m.Forward == nil &&
		m.SenderChat == nil && m.GuestUser == nil && m.GuestChat == nil && m.BusinessID == ""
}

func (m *message) appealAttachment() managedguard.AppealAttachment {
	if m.nativeAppealMedia.File != "" {
		return m.nativeAppealMedia
	}
	if len(m.Photos) > 0 {
		return managedguard.AppealAttachment{Kind: "photo", File: m.Photos[len(m.Photos)-1].ID}
	}
	for _, file := range []managedguard.AppealAttachment{
		{Kind: "animation", File: m.Animation.ID},
		{Kind: "video", File: m.Video.ID},
		{Kind: "audio", File: m.Audio.ID},
		{Kind: "voice", File: m.Voice.ID},
		{Kind: "video_note", File: m.VideoNote.ID},
		{Kind: "sticker", File: m.Sticker.ID},
		{Kind: "document", File: m.Document.ID},
	} {
		if file.File != "" {
			return file
		}
	}
	return managedguard.AppealAttachment{}
}

func (m *message) appealEvidence() *managedguard.AppealEvidence {
	body := strings.TrimSpace(m.Text)
	if body == "" {
		body = strings.TrimSpace(m.Caption)
	}
	proof := &managedguard.AppealEvidence{Text: body, SourceMessageID: m.ID}
	if file := m.appealAttachment(); file.Valid() {
		proof.Files = []managedguard.AppealAttachment{file}
	}
	if len(body) > 16<<10 || body == "" && len(proof.Files) == 0 {
		return nil
	}
	return proof
}

func (r *Runtime) appealBound(ctx context.Context, chat *tenant.ManagedChat) (bool, error) {
	if chat == nil || !chat.Enabled || chat.ChatType != tenant.ChatTypeSupergroup ||
		(r.appealLegacyDefault && chat.TenantID == tenant.DefaultTenantID && chat.CommunityID == tenant.DefaultCommunityID) ||
		(r.customOwner != "" && r.customOwner != chat.TenantID) {
		return false, nil
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: chat.TenantID, CommunityID: chat.CommunityID})
	bound, err := r.repo.BoundCustomBot(ctx, chat.ID)
	if err != nil {
		return false, err
	}
	if r.customOwner != "" {
		return bound != "" && r.account == "custom-"+bound, nil
	}
	return (r.account == "main" || r.account == "main-native") && bound == "", nil
}

// routeManagedAppeal distinguishes prompt ownership from current evidence
// eligibility. Replies to previously issued prompts stay out of legacy intake.
func (r *Runtime) routeManagedAppeal(ctx context.Context, m *message) (bool, string, string, task, error) {
	if r.guard == nil || r.account == "assistant" || m == nil {
		return false, "", "", task{}, nil
	}
	var chat *tenant.ManagedChat
	var job task
	var err error
	kind := appealStart
	eligible := validAppealPrivateMessage(m) && (r.customOwner == "" || r.customAppealReady)
	claimed := false
	if id := managedAppealStartAsset(m.Text); id != "" && eligible {
		chat, err = managedguard.ResolveAppealAsset(ctx, r.db, id)
	} else if m.Chat.Type == "private" && m.Chat.ID > 0 && m.From != nil && m.From.ID == m.Chat.ID && !m.From.Bot &&
		m.ReplyTo != nil && m.ReplyTo.ID > 0 && m.ID > m.ReplyTo.ID && m.ReplyTo.Chat.ID == m.Chat.ID {
		fields := strings.Fields(m.Text)
		if eligible && (len(fields) == 0 || fields[0] != "/start") {
			job.AppealEvidence = m.appealEvidence()
		}
		if job.AppealEvidence != nil {
			kind = appealSubmit
			job.MessageID = m.ReplyTo.ID
			chat, job.AppealID, err = managedguard.ResolveAppealPrompt(ctx, r.db, r.botID, m.From.ID, m.ReplyTo.ID)
		}
		if err != nil {
			return false, "", "", task{}, err
		}
		if chat == nil {
			owner, err := managedguard.ResolveAppealPromptOwner(ctx, r.db, r.botID, m.From.ID, m.ReplyTo.ID)
			return owner != nil, "", "", task{}, err
		}
		claimed = true
	} else {
		return false, "", "", task{}, nil
	}
	if err != nil {
		return false, "", "", task{}, err
	}
	ok, err := r.appealBound(ctx, chat)
	if err != nil || !ok {
		return claimed, "", "", task{}, err
	}
	job.Asset, job.Community, job.ChatID, job.User = chat.ID, chat.CommunityID, chat.TelegramChatID, m.From.ID
	return true, kind, chat.TenantID, job, nil
}

func (r *Runtime) routeAppealBanChange(ctx context.Context, group, user, occurred int64) (string, task, error) {
	if r.guard == nil || group >= 0 || user <= 0 || user == r.botID || occurred <= 0 {
		return "", task{}, nil
	}
	chat, err := r.repo.ResolveChatOwner(ctx, group)
	if errors.Is(err, tenantstore.ErrNotFound) {
		return "", task{}, nil
	}
	if err != nil {
		return "", task{}, err
	}
	ok, err := r.appealBound(ctx, chat)
	if err != nil || !ok {
		return "", task{}, err
	}
	ok, err = r.boundAt(ctx, chat, occurred)
	if err != nil || !ok {
		return "", task{}, err
	}
	return chat.TenantID, task{Asset: chat.ID, Community: chat.CommunityID, ChatID: chat.TelegramChatID, User: user, Occurred: occurred}, nil
}

func (r *Runtime) routeWebhookAppealBanChange(ctx context.Context, v *memberTransition) (string, task, error) {
	if v == nil || v.Chat.Type != "supergroup" || v.New.User.Bot || v.Old.User.ID != v.New.User.ID {
		return "", task{}, nil
	}
	old, current := v.Old.Status == "kicked", v.New.Status == "kicked"
	if old == current && (!current || v.Old.UntilDate == v.New.UntilDate) {
		return "", task{}, nil
	}
	return r.routeAppealBanChange(ctx, v.Chat.ID, v.New.User.ID, v.Date)
}

func (r *Runtime) nativeAppealBanChange(ctx context.Context, v mtproto.ParticipantEvent) error {
	old, current := v.PrevBannedRights.ViewMessages, v.IsBanned
	if v.User.IsBot || old == current && (!current || v.PrevBannedRights.UntilDate == v.BannedRights.UntilDate) {
		return nil
	}
	tid, job, err := r.routeAppealBanChange(ctx, v.ChatID, v.UserID, v.Date.Unix())
	if err != nil || tid == "" {
		return err
	}
	key := sha256.Sum256([]byte(fmt.Sprintf("appeal-ban/%d/%d/%d/%d/%t/%t/%d", v.ChatID, v.UserID, v.Date.Unix(), v.QTS, old, current, v.BannedRights.UntilDate)))
	return r.nativeEvent(ctx, tid, job.Asset, key, func(n int64) error {
		return r.enqueueTask(ctx, r.account, n, appealBanChange, tid, job)
	})
}

func (r *Runtime) consumeManagedAppeal(ctx, parent context.Context, e entry) error {
	partition := "user:" + formatID(e.body.User)
	if e.kind == appealBanChange {
		partition = "asset:" + e.body.Asset
	}
	if e.partition != partition {
		return r.finish(parent, e, "rejected")
	}
	chat, err := managedguard.ResolveAppealAsset(ctx, r.db, e.body.Asset)
	if err != nil {
		return r.retry(parent, e)
	}
	if chat == nil || chat.TenantID != e.tenant || chat.CommunityID != e.body.Community ||
		chat.TelegramChatID != e.body.ChatID || e.body.User <= 0 || e.body.User == r.botID {
		return r.finish(parent, e, "rejected")
	}
	bound, err := r.appealBound(ctx, chat)
	if err != nil {
		return r.retry(parent, e)
	}
	if !bound {
		return r.finish(parent, e, "rejected")
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: e.tenant, CommunityID: chat.CommunityID, ActorID: "tg:" + formatID(e.body.User)})
	if e.kind == appealBanChange {
		if err = r.guard.EndAppealForBanChange(ctx, *chat, r.botID, e.body.User, e.body.Occurred); err != nil {
			return r.retry(parent, e)
		}
		return r.finish(parent, e, "done")
	}
	if r.customOwner != "" && !r.customAppealReady {
		return r.finish(parent, e, "rejected")
	}
	var locale string
	err = r.db.Raw().QueryRowContext(ctx, `SELECT locale FROM communities WHERE tenant_id=? AND id=?`, e.tenant, chat.CommunityID).Scan(&locale)
	if errors.Is(err, sql.ErrNoRows) {
		return r.finish(parent, e, "rejected")
	}
	if err != nil {
		return r.retry(parent, e)
	}
	reply := func(key string) tg.DirectSendMessageParams {
		return tg.DirectSendMessageParams{
			ChatID:                e.body.User,
			Text:                  i18n.TLang(locale, key, map[string]string{"chat": chat.Title}),
			DisableWebPagePreview: true,
		}
	}
	outcome := func(a managedguard.Appeal) tg.DirectSendMessageParams {
		p := reply("members.appeal.state." + a.Status)
		if reason := strings.TrimSpace(a.DecisionReason); reason != "" {
			p.Text += "\n\n" + reason
		}
		return p
	}
	member, err := r.api.GetChatMember(ctx, r.token, chat.TelegramChatID, e.body.User)
	if err != nil {
		var flood *tg.RetryAfterError
		var rejected *tg.BotAPIError
		if errors.As(err, &flood) {
			delay := max(time.Second, time.Duration(min(flood.RetryAfter, 86400)*float64(time.Second)))
			return r.deferEntry(parent, e, delay, false)
		}
		if errors.As(err, &rejected) && rejected.ErrorCode >= 400 && rejected.ErrorCode < 500 {
			return r.sendPrivateReply(ctx, e, reply("members.appeal.applicant_unavailable"))
		}
		return r.retry(parent, e)
	}
	if member == nil || member.Type == "" || member.Type == models.ChatMemberTypeBanned &&
		(member.Banned == nil || member.Banned.User == nil || member.Banned.User.ID != e.body.User || member.Banned.User.IsBot) {
		return r.retry(parent, e)
	}
	if member.Type != models.ChatMemberTypeBanned ||
		(member.Banned.UntilDate != 0 && int64(member.Banned.UntilDate) <= r.now().Unix()) {
		if err = r.guard.EndAppealForBanChange(ctx, *chat, r.botID, e.body.User, r.now().Unix()); err != nil {
			return r.retry(parent, e)
		}
		if e.kind == appealStart {
			decision, err := r.guard.LatestAppealDecision(ctx, *chat, r.botID, e.body.User)
			if err == nil {
				status := outcome(decision)
				if decision.Status == "rejected" {
					status.Text = reply("members.appeal.applicant_no_ban").Text + "\n\n" + status.Text
				}
				return r.sendPrivateReply(ctx, e, status)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return r.retry(parent, e)
			}
		}
		return r.sendPrivateReply(ctx, e, reply("members.appeal.applicant_no_ban"))
	}
	until := int64(member.Banned.UntilDate)
	if e.kind == appealSubmit {
		if e.body.AppealEvidence == nil || e.body.MessageID <= 0 || e.body.AppealEvidence.SourceMessageID <= e.body.MessageID {
			return r.finish(parent, e, "invalid")
		}
		err = r.guard.SubmitAppeal(ctx, *chat, e.body.AppealID, r.botID, e.body.User, e.body.MessageID, until, *e.body.AppealEvidence)
		switch {
		case errors.Is(err, managedguard.ErrAppealState):
			return r.sendPrivateReply(ctx, e, reply("appeal.source_changed"))
		case errors.Is(err, managedguard.ErrAppealInput):
			return r.finish(parent, e, "invalid")
		case err != nil:
			return r.retry(parent, e)
		}
		return r.sendPrivateReply(ctx, e, reply("members.appeal.state.pending"))
	}
	appeal, err := r.guard.OpenAppeal(ctx, *chat, r.botID, e.body.User, until)
	if err != nil {
		return r.retry(parent, e)
	}
	if appeal.Status != "draft" && appeal.Status != "need_info" {
		return r.sendPrivateReply(ctx, e, outcome(appeal))
	}
	prompt := reply("members.appeal.applicant_prompt")
	if appeal.Status == "need_info" {
		prompt.Text = outcome(appeal).Text + "\n\n" + prompt.Text
	}
	prompt.ReplyMarkup = models.ForceReply{ForceReply: true}
	return r.sendInteractiveReplyWithReceipt(ctx, e, e.body.User, prompt, func(ctx context.Context, id int64) error {
		return r.guard.RecordAppealPrompt(ctx, *chat, appeal, id)
	})
}
