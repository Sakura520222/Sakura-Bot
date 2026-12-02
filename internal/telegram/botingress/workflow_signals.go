package botingress

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/automation"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"strings"
	"time"
)

type signalUser struct {
	ID  int64 `json:"id"`
	Bot bool  `json:"is_bot"`
}
type memberState struct {
	Status    string     `json:"status"`
	User      signalUser `json:"user"`
	Member    bool       `json:"is_member"`
	UntilDate int64      `json:"until_date"`
}

func (s memberState) present() bool {
	return s.Status == "member" || s.Status == "administrator" || s.Status == "creator" || s.Status == "restricted" && s.Member
}
func (s memberState) absent() bool {
	return s.Status == "left" || s.Status == "kicked" || s.Status == "restricted" && !s.Member
}

type memberTransition struct {
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
	From signalUser  `json:"from"`
	Date int64       `json:"date"`
	Old  memberState `json:"old_chat_member"`
	New  memberState `json:"new_chat_member"`
}

func (r *Runtime) UseWorkflowSignals(s *automation.Store) { r.flows = s }
func (r *Runtime) boundAt(ctx context.Context, chat *tenant.ManagedChat, at int64) (bool, error) {
	stamp := "UNIX_TIMESTAMP(created_at)"
	if r.dialect != database.DialectMySQL {
		stamp = "CAST(strftime('%s',created_at) AS INTEGER)"
	}
	var n int
	e := r.db.Raw().QueryRowContext(ctx, "SELECT COUNT(*) FROM managed_chats WHERE tenant_id=? AND community_id=? AND id=? AND telegram_chat_id=? AND enabled=TRUE AND "+stamp+"<=?", chat.TenantID, chat.CommunityID, chat.ID, chat.TelegramChatID, at).Scan(&n)
	return n == 1, e
}
func (r *Runtime) routeSignal(ctx context.Context, u update, chat *tenant.ManagedChat) (bool, string, string, task, error) {
	var group, at int64
	var typ, kind string
	var j task
	m := u.Message
	switch {
	case u.ChatMember != nil:
		v := u.ChatMember
		if !v.Old.absent() || !v.New.present() || v.Old.User.ID != v.New.User.ID || v.New.User.ID <= 0 || v.New.User.ID == r.botID || v.New.User.Bot {
			return true, "", "", j, nil
		}
		group, typ, at, kind = v.Chat.ID, v.Chat.Type, v.Date, "workflow_join"
		j.User = v.From.ID
		j.Command, j.CommandID = "bot-member", u.ID
		j.Members = []int64{v.New.User.ID}
	case m != nil && len(m.NewMembers) > 0 && m.Forward == nil && m.ViaBot == nil && m.BusinessID == "":
		group, typ, at, kind = m.Chat.ID, m.Chat.Type, m.Date, "workflow_join"
		j.Command, j.CommandID = "bot-service", m.ID
		if m.From != nil {
			j.User = m.From.ID
		}
		if len(m.NewMembers) > 100 {
			return true, "", "", j, nil
		}
		for _, p := range m.NewMembers {
			if p.ID > 0 && p.ID != r.botID && !p.Bot {
				j.Members = append(j.Members, p.ID)
			}
		}
		if len(j.Members) == 0 {
			return true, "", "", j, nil
		}
	case m != nil && m.ReplyTo != nil && m.ID > m.ReplyTo.ID && m.ReplyTo.ID > 0 && m.ReplyTo.Chat.ID == m.Chat.ID && m.From != nil && m.From.ID > 0 && !m.From.Bot && m.Forward == nil && m.SenderChat == nil && m.GuestUser == nil && m.GuestChat == nil && m.BusinessID == "" && m.ViaBot == nil:
		cmd, mention, directed := strings.Cut(strings.TrimSpace(m.Text), "@")
		if cmd != "/report" {
			return false, "", "", j, nil
		}
		if directed {
			if len(mention) < 1 || len(mention) > 32 {
				return true, "", "", j, nil
			}
			j.Alias = mention
		}
		group, typ, at, kind = m.Chat.ID, m.Chat.Type, m.Date, "guard_report"
		j.User = m.From.ID
		j.CommandID = m.ID
		j.MessageID = m.ReplyTo.ID
	default:
		return false, "", "", j, nil
	}
	if group >= 0 || (typ != "group" && typ != "supergroup") || at <= 0 {
		return true, "", "", j, nil
	}
	if chat == nil {
		var e error
		chat, e = r.repo.ResolveChatOwner(ctx, group)
		if errors.Is(e, tenantstore.ErrNotFound) {
			return true, "", "", j, nil
		}
		if e != nil {
			return true, "", "", j, e
		}
	}
	if !chat.Enabled || string(chat.ChatType) != typ || at < chat.CreatedAt.Unix() {
		return true, "", "", j, nil
	}
	j.ChatID = group
	bound, e := r.boundAt(ctx, chat, at)
	if e != nil || !bound {
		return true, "", "", task{}, e
	}
	j.Asset = chat.ID
	if kind == "workflow_join" {
		wanted, e := r.flows.WantsMember(ctx, *chat, at)
		if e != nil || !wanted {
			return true, "", "", task{}, e
		}
	}
	j.Community = chat.CommunityID
	j.Occurred = at
	return true, kind, chat.TenantID, j, nil
}
func (r *Runtime) consumeSignal(ctx, parent context.Context, e entry) error {
	chat, err := r.repo.ResolveChatOwner(ctx, e.body.ChatID)
	if errors.Is(err, tenantstore.ErrNotFound) || err == nil && (!chat.Enabled || chat.ID != e.body.Asset || chat.CommunityID != e.body.Community || chat.TenantID != e.tenant || chat.CreatedAt.Unix() > e.body.Occurred) {
		return r.finish(parent, e, "rejected")
	}
	if err != nil {
		return r.retry(parent, e)
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: e.tenant, CommunityID: chat.CommunityID, ActorID: "tg:" + formatID(e.body.User)})
	if e.kind == "workflow_join" {
		for _, u := range e.body.Members {
			if err = r.flows.Member(ctx, *chat, u, e.body.Occurred, e.body.User > 0 && e.body.User != u, e.body.Command, e.body.CommandID); err != nil {
				return r.retry(parent, e)
			}
		}
		if e.body.AppealMemberID > 0 && r.guard != nil {
			bound, err := r.appealBound(ctx, chat)
			if err == nil && bound {
				err = r.guard.EndAppealForBanChange(ctx, *chat, r.botID, e.body.AppealMemberID, e.body.Occurred)
			}
			if err != nil {
				return r.retry(parent, e)
			}
		}
	} else {
		p, check := r.guard.Policy(ctx, *chat)
		if errors.Is(check, managedguard.ErrAsset) || check == nil && (p.Mode == "off" || p.EnabledSince > e.body.Occurred) {
			return r.finish(parent, e, "rejected")
		}
		if check != nil {
			return r.retry(parent, e)
		}
		if e.body.Alias != "" {
			_, name := r.Identity(ctx)
			if name == "" {
				return r.retry(parent, e)
			}
			if !strings.EqualFold(name, e.body.Alias) {
				return r.finish(parent, e, "rejected")
			}
		}
		_, err = r.liveMember(ctx, chat.TelegramChatID, e.body.User)
		if denied(err) {
			return r.finish(parent, e, "rejected")
		}
		if err != nil {
			return r.retry(parent, e)
		}
		err = r.guard.Report(ctx, *chat, r.botID, e.body.User, e.body.CommandID, e.body.MessageID, e.body.Occurred, r.flows.Reported)
		if errors.Is(err, managedguard.ErrAsset) || errors.Is(err, managedguard.ErrPolicy) {
			return r.finish(parent, e, "rejected")
		}
		if err != nil {
			return r.retry(parent, e)
		}
	}
	return r.finish(parent, e, "done")
}
func (r *Runtime) NativeMember(ctx context.Context, v mtproto.ParticipantEvent) error {
	if r.account != "main-native" {
		return nil
	}
	if err := r.nativeAppealBanChange(ctx, v); err != nil {
		return err
	}
	if r.flows == nil || v.WasPresent || !v.IsPresent || v.UserID <= 0 || v.UserID == r.botID || v.User.IsBot || v.ChatID >= 0 || v.Date.Unix() <= 0 || (v.Kind != "join" && v.Kind != "add") {
		return nil
	}
	chat, e := r.repo.ResolveChatOwner(ctx, v.ChatID)
	if errors.Is(e, tenantstore.ErrNotFound) {
		return nil
	}
	if e != nil {
		return e
	}
	if !chat.Enabled || chat.ChatType != tenant.ChatTypeGroup && chat.ChatType != tenant.ChatTypeSupergroup || v.Date.Before(chat.CreatedAt.Truncate(time.Second)) {
		return nil
	}
	j := task{Asset: chat.ID, Community: chat.CommunityID, ChatID: v.ChatID, User: v.ActorID, Members: []int64{v.UserID}, Occurred: v.Date.Unix()}
	wanted, e := r.flows.WantsMember(ctx, *chat, j.Occurred)
	if e != nil || !wanted {
		return e
	}
	bound, e := r.boundAt(ctx, chat, j.Occurred)
	if e != nil || !bound {
		return e
	}
	j.Command, j.CommandID = "native-member", int64(v.QTS)
	if v.ActionMessageID > 0 {
		j.Command, j.CommandID = "native-service", int64(v.ActionMessageID)
	} else if v.QTS <= 0 {
		j.Command, j.CommandID = "native-time", j.Occurred
	}
	key := sha256.Sum256([]byte(fmt.Sprintf("join/%d/%d/%d/%s/%d", v.ChatID, v.UserID, j.Occurred, j.Command, j.CommandID)))
	return r.nativeEvent(ctx, chat.TenantID, chat.ID, key, func(n int64) error { return r.enqueueTask(ctx, r.account, n, "workflow_join", chat.TenantID, j) })
}
