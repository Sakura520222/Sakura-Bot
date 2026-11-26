package mtproto

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// WebhookEvent is the deliberately small, replayable part of the Bot API
// update. Typed Telegram RPC objects, nested message bodies and tokens are not stored.
type WebhookEvent struct {
	MemberStream string             `json:"member_stream,omitempty"`
	ServiceID    int64              `json:"service_id,omitempty"`
	Kind         string             `json:"kind"`
	ChatID       int64              `json:"chat"`
	Username     string             `json:"username,omitempty"`
	Occurred     int64              `json:"at,omitempty"`
	Actor        int64              `json:"actor,omitempty"`
	Message      *IncomingMessage   `json:"message,omitempty"`
	Callback     *CallbackEvent     `json:"callback,omitempty"`
	CallbackID   string             `json:"callback_id,omitempty"`
	Participants []ParticipantEvent `json:"participants,omitempty"`
	JoinRequest  *JoinRequestEvent  `json:"join_request,omitempty"`
}
type webhookPeer struct {
	ID       int64  `json:"id"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	Username string `json:"username"`
}
type webhookUser struct {
	ID       int64  `json:"id"`
	Bot      bool   `json:"is_bot"`
	First    string `json:"first_name"`
	Last     string `json:"last_name"`
	Username string `json:"username"`
}

func (u webhookUser) profile() ProfileSummary {
	return ProfileSummary{ID: u.ID, IsBot: u.Bot, FirstName: u.First, LastName: u.Last, Username: u.Username}
}

type wireEntity struct {
	Kind     string      `json:"type"`
	Offset   int         `json:"offset"`
	Length   int         `json:"length"`
	URL      string      `json:"url"`
	Language string      `json:"language"`
	User     webhookUser `json:"user"`
}
type wireFile struct {
	ID     string `json:"file_unique_id"`
	Size   int64  `json:"file_size"`
	Mime   string `json:"mime_type"`
	Name   string `json:"file_name"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}
type wireMessage struct {
	ID              int          `json:"message_id"`
	Date            int64        `json:"date"`
	Edit            int64        `json:"edit_date"`
	Chat            webhookPeer  `json:"chat"`
	From            webhookUser  `json:"from"`
	Sender          webhookPeer  `json:"sender_chat"`
	Text            string       `json:"text"`
	Caption         string       `json:"caption"`
	Entities        []wireEntity `json:"entities"`
	CaptionEntities []wireEntity `json:"caption_entities"`
	Thread          int          `json:"message_thread_id"`
	Group           string       `json:"media_group_id"`
	Protected       bool         `json:"has_protected_content"`
	Business        string       `json:"business_connection_id"`
	Via             webhookUser  `json:"via_bot"`
	Guest           webhookUser  `json:"guest_bot_caller_user"`
	GuestChat       webhookPeer  `json:"guest_bot_caller_chat"`
	Reply           *struct {
		ID   int         `json:"message_id"`
		Chat webhookPeer `json:"chat"`
	} `json:"reply_to_message"`
	Forward *struct {
		Type   string      `json:"type"`
		User   webhookUser `json:"sender_user"`
		Sender webhookPeer `json:"sender_chat"`
		Chat   webhookPeer `json:"chat"`
		Name   string      `json:"sender_user_name"`
		ID     int         `json:"message_id"`
		Author string      `json:"author_signature"`
		Date   int64       `json:"date"`
	} `json:"forward_origin"`
	New       []webhookUser   `json:"new_chat_members"`
	Left      *webhookUser    `json:"left_chat_member"`
	Shared    json.RawMessage `json:"chat_shared"`
	Photo     []wireFile      `json:"photo"`
	Document  *wireFile       `json:"document"`
	Video     *wireFile       `json:"video"`
	Voice     *wireFile       `json:"voice"`
	Audio     *wireFile       `json:"audio"`
	Animation *wireFile       `json:"animation"`
	Sticker   *wireFile       `json:"sticker"`
	Markup    json.RawMessage `json:"reply_markup"`
}
type wireMember struct {
	Status string      `json:"status"`
	User   webhookUser `json:"user"`
	Member bool        `json:"is_member"`
	Until  int64       `json:"until_date"`
}
type wireTransition struct {
	Chat webhookPeer `json:"chat"`
	From webhookUser `json:"from"`
	Date int64       `json:"date"`
	Old  wireMember  `json:"old_chat_member"`
	New  wireMember  `json:"new_chat_member"`
}

func (m wireMember) present() bool {
	return m.Status == "member" || m.Status == "administrator" || m.Status == "creator" || m.Status == "restricted" && m.Member
}
func (p webhookPeer) valid() bool {
	return p.ID > 0 && p.Type == "private" || p.ID < 0 && (p.Type == "group" || p.Type == "supergroup" || p.Type == "channel")
}

func reservedLegacyText(s string) bool {
	f := strings.Fields(s)
	if len(f) != 2 {
		return false
	}
	cmd, _, _ := strings.Cut(f[0], "@")
	return cmd == "/start" && (strings.HasPrefix(f[1], "bind_") || strings.HasPrefix(f[1], "ag_"))
}

// ParseWebhookEvent also returns the peer for unhandled channel/group updates.
// This lets hosted routing fence the initial binding even without a legacy delivery.
func ParseWebhookEvent(raw []byte, bot int64) (WebhookEvent, error) {
	var u struct {
		Message  *wireMessage `json:"message"`
		Edit     *wireMessage `json:"edited_message"`
		Post     *wireMessage `json:"channel_post"`
		PostEdit *wireMessage `json:"edited_channel_post"`
		Callback *struct {
			ID      string       `json:"id"`
			From    webhookUser  `json:"from"`
			Message *wireMessage `json:"message"`
			Data    string       `json:"data"`
		} `json:"callback_query"`
		Member    *wireTransition `json:"chat_member"`
		BotMember *wireTransition `json:"my_chat_member"`
		Request   *struct {
			Chat webhookPeer `json:"chat"`
			From webhookUser `json:"from"`
			Date int64       `json:"date"`
			Bio  string      `json:"bio"`
			DM   int64       `json:"user_chat_id"`
		} `json:"chat_join_request"`
	}
	var ev WebhookEvent
	if err := json.Unmarshal(raw, &u); err != nil {
		return ev, err
	}
	if q := u.Callback; q != nil {
		m := q.Message
		if m == nil || !m.Chat.valid() {
			return ev, nil
		}
		ev.ChatID, ev.Username, ev.Actor, ev.Occurred = m.Chat.ID, m.Chat.Username, q.From.ID, m.Date
		if q.ID == "" || len(q.ID) > 128 || q.From.ID <= 0 || q.From.Bot || m.Date <= 0 || m.ID <= 0 || m.From.ID != bot || !m.From.Bot || m.Forward != nil || q.Data == "" || len(q.Data) > 64 || strings.HasPrefix(q.Data, "ag_y_") || strings.HasPrefix(q.Data, "ag_n_") || m.Chat.ID > 0 && m.Chat.ID != q.From.ID {
			return ev, nil
		}
		sum := sha256.Sum256([]byte(q.ID))
		id := int64(binary.BigEndian.Uint64(sum[:8]) & math.MaxInt64)
		if id == 0 {
			id = 1
		}
		ev.Kind, ev.CallbackID = "callback", q.ID
		ev.Callback = &CallbackEvent{QueryID: id, SenderID: q.From.ID, Sender: q.From.profile(), ChatID: m.Chat.ID, MessageID: m.ID, Data: []byte(q.Data)}
		return ev, nil
	}
	if u.BotMember != nil && u.BotMember.New.User.ID == bot {
		u.Member = u.BotMember
	}
	if v := u.Member; v != nil && v.Chat.valid() && v.Chat.ID < 0 {
		ev.MemberStream = "member"
		ev.ChatID, ev.Username, ev.Actor, ev.Occurred = v.Chat.ID, v.Chat.Username, v.From.ID, v.Date
		if v.Date <= 0 || v.New.User.ID <= 0 || v.New.User.ID != v.Old.User.ID {
			return ev, nil
		}
		old, now := v.Old.present(), v.New.present()
		kind := "permissions"
		switch {
		case !old && now:
			kind = "add"
			if v.From.ID == v.New.User.ID {
				kind = "join"
			}
		case old && !now:
			kind = "leave"
			if v.New.Status == "kicked" {
				kind = "kick"
			}
		case v.New.Status == "administrator" || v.Old.Status == "administrator":
			kind = "admin"
		}
		ev.Kind = "participants"
		ev.Participants = []ParticipantEvent{{ChatID: v.Chat.ID, ActorID: v.From.ID, UserID: v.New.User.ID, User: v.New.User.profile(), Kind: kind, WasPresent: old, IsPresent: now, IsBanned: v.New.Status == "kicked", IsAdmin: v.New.Status == "administrator" || v.New.Status == "creator", Date: time.Unix(v.Date, 0)}}
		return ev, nil
	}
	if v := u.Request; v != nil && v.Chat.valid() && v.Chat.ID < 0 {
		ev.ChatID, ev.Username, ev.Actor, ev.Occurred = v.Chat.ID, v.Chat.Username, v.From.ID, v.Date
		if v.Date <= 0 || v.From.ID <= 0 || v.From.Bot {
			return ev, nil
		}
		ev.Kind = "join_request"
		ev.JoinRequest = &JoinRequestEvent{ChatID: v.Chat.ID, UserID: v.From.ID, User: v.From.profile(), Bio: v.Bio, Date: time.Unix(v.Date, 0)}
		return ev, nil
	}
	m := u.Message
	kind := "message"
	if u.Post != nil {
		m = u.Post
	}
	if u.Edit != nil {
		m = u.Edit
		kind = "edit"
	}
	if u.PostEdit != nil {
		m = u.PostEdit
		kind = "edit"
	}
	if m == nil || !m.Chat.valid() {
		return ev, nil
	}
	ev.ChatID, ev.Username, ev.Actor, ev.Occurred = m.Chat.ID, m.Chat.Username, m.From.ID, m.Date
	if kind == "edit" {
		ev.Occurred = m.Edit
	}
	if m.Date <= 0 || m.ID <= 0 || kind == "edit" && m.Edit < m.Date || m.Business != "" || m.Guest.ID != 0 || m.GuestChat.ID != 0 || len(m.Shared) != 0 || reservedLegacyText(m.Text) || m.Chat.ID > 0 && (m.From.ID != m.Chat.ID || m.From.Bot) {
		return ev, nil
	}
	// Group service messages also occur when the Bot cannot receive chat_member.
	// The durable dispatcher coalesces the two authenticated transition streams.
	if len(m.New) > 0 || m.Left != nil {
		if kind != "message" || m.Chat.ID >= 0 || m.Chat.Type == "channel" || m.Forward != nil || len(m.New) > 100 {
			return ev, nil
		}
		ev.Kind, ev.MemberStream, ev.ServiceID = "participants", "service", int64(m.ID)
		for _, u := range m.New {
			if u.ID <= 0 {
				continue
			}
			k := "add"
			if u.ID == m.From.ID {
				k = "join"
			}
			ev.Participants = append(ev.Participants, ParticipantEvent{ChatID: m.Chat.ID, ActorID: m.From.ID, UserID: u.ID, User: u.profile(), Kind: k, IsPresent: true, Date: time.Unix(m.Date, 0), ActionMessageID: m.ID})
		}
		if u := m.Left; u != nil && u.ID > 0 {
			k := "leave"
			if m.From.ID != 0 && u.ID != m.From.ID {
				k = "kick"
			}
			ev.Participants = append(ev.Participants, ParticipantEvent{ChatID: m.Chat.ID, ActorID: m.From.ID, UserID: u.ID, User: u.profile(), Kind: k, WasPresent: true, Date: time.Unix(m.Date, 0), ActionMessageID: m.ID})
		}
		if len(ev.Participants) == 0 {
			ev.Kind = ""
		}
		return ev, nil
	}
	msg := &IncomingMessage{ID: m.ID, Date: time.Unix(m.Date, 0), ChatID: m.Chat.ID, IsPrivate: m.Chat.Type == "private", IsSupergroup: m.Chat.Type == "supergroup", IsBasicGroup: m.Chat.Type == "group", IsBroadcast: m.Chat.Type == "channel", ChatTitle: m.Chat.Title, ChatUsername: m.Chat.Username, SenderID: m.From.ID, Sender: m.From.profile(), SenderChatID: m.Sender.ID, ViaBotID: m.Via.ID, IsOut: m.From.ID == bot, ProtectedContent: m.Protected, Text: m.Text, HasButtons: len(m.Markup) > 0, ReplyToTopID: m.Thread}
	es := m.Entities
	if msg.Text == "" {
		msg.Text = m.Caption
		es = m.CaptionEntities
	}
	for _, e := range es {
		if e.Offset < 0 || e.Length <= 0 {
			continue
		}
		k := e.Kind
		if k == "text_link" {
			k = "text_url"
		}
		if k == "strikethrough" {
			k = "strike"
		}
		msg.Entities = append(msg.Entities, EntitySpan{Kind: k, Offset: e.Offset, Length: e.Length, URL: e.URL, Language: e.Language, UserID: e.User.ID})
	}
	if m.Edit > 0 {
		t := time.Unix(m.Edit, 0)
		msg.EditDate = &t
	}
	if m.Reply != nil && m.Reply.Chat.ID == m.Chat.ID {
		msg.ReplyToMsgID = m.Reply.ID
	}
	msg.GroupedID, _ = strconv.ParseInt(m.Group, 10, 64)
	if f := m.Forward; f != nil {
		from := f.User.ID
		if f.Sender.ID != 0 {
			from = f.Sender.ID
		}
		if f.Chat.ID != 0 {
			from = f.Chat.ID
		}
		msg.FwdFrom = &ForwardHeader{FromID: from, FromName: f.Name, ChannelPost: f.ID, PostAuthor: f.Author, Date: time.Unix(f.Date, 0)}
	}
	var file *wireFile
	media := ""
	switch {
	case len(m.Photo) > 0:
		file = &m.Photo[len(m.Photo)-1]
		media = "photo"
	case m.Document != nil:
		file = m.Document
		media = "document"
	case m.Video != nil:
		file = m.Video
		media = "video"
	case m.Voice != nil:
		file = m.Voice
		media = "voice"
	case m.Audio != nil:
		file = m.Audio
		media = "audio"
	case m.Animation != nil:
		file = m.Animation
		media = "gif"
	case m.Sticker != nil:
		file = m.Sticker
		media = "sticker"
	}
	if file != nil {
		msg.Media = &MediaAttachment{Kind: media, MediaID: file.ID, FileSize: file.Size, MimeType: file.Mime, FileName: file.Name, Width: file.Width, Height: file.Height}
	}
	ev.Kind, ev.Message = kind, msg
	return ev, nil
}

type webhookContextKey struct{}
type webhookDelivery struct {
	failed *atomic.Bool
	handle int64
	id     string
	answer func(context.Context, string, string, bool) error
}

// NoteWebhookError lets legacy void-return handlers record an unconfirmed effect
// without changing native MTProto delivery or persisting provider error text.
func NoteWebhookError(ctx context.Context, err error) {
	if err != nil {
		if w, ok := ctx.Value(webhookContextKey{}).(webhookDelivery); ok {
			w.failed.Store(true)
		}
	}
}

func IsWebhookDelivery(ctx context.Context) bool {
	_, ok := ctx.Value(webhookContextKey{}).(webhookDelivery)
	return ok
}
func (d *Dispatcher) DispatchWebhook(ctx context.Context, e WebhookEvent, answer func(context.Context, string, string, bool) error) error {
	marker := webhookDelivery{answer: answer, id: e.CallbackID, failed: new(atomic.Bool)}
	if e.Callback != nil {
		marker.handle = e.Callback.QueryID
	}
	ctx = context.WithValue(ctx, webhookContextKey{}, marker)
	switch e.Kind {
	case "message", "edit":
		if e.Message == nil {
			return errors.New("missing webhook message")
		}
		if e.Kind == "message" {
			for _, fn := range snapshotHandlers(&d.mu, &d.newMsgHandlers) {
				fn(ctx, e.Message)
			}
		} else {
			for _, fn := range snapshotHandlers(&d.mu, &d.editMsgHandlers) {
				fn(ctx, e.Message)
			}
		}
	case "participants":
		for _, ev := range e.Participants {
			for _, fn := range snapshotHandlers(&d.mu, &d.partHandlers) {
				fn(ctx, ev)
			}
		}
	case "join_request":
		if e.JoinRequest == nil {
			return errors.New("missing webhook join request")
		}
		for _, fn := range snapshotHandlers(&d.mu, &d.joinReqHandlers) {
			fn(ctx, *e.JoinRequest)
		}
	case "callback":
		if e.Callback == nil || answer == nil {
			return errors.New("missing callback delivery")
		}
		for _, fn := range snapshotHandlers(&d.mu, &d.callbackHandlers) {
			fn(ctx, *e.Callback)
		}
	default:
		return errors.New("unknown original Bot update")
	}
	if marker.failed.Load() {
		return errors.New("an original Bot effect is unconfirmed")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}
