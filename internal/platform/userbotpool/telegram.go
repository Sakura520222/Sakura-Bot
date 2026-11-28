// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package userbotpool

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"math/big"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/config"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/opmetrics"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/vectorstore"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/gotd/td/bin"
	tdcrypto "github.com/gotd/td/crypto"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type Telegram struct {
	AppID   int
	AppHash string
	live    *telegramLiveSession
}

func TelegramFromConfig(cfg *config.Config) (Telegram, error) {
	id, err := cfg.TelegramAPIID()
	if err != nil || id <= 0 || cfg.TelegramAPIHash() == "" {
		return Telegram{}, errors.New("configure TELEGRAM_API_ID and TELEGRAM_API_HASH")
	}
	return Telegram{AppID: id, AppHash: cfg.TelegramAPIHash()}, nil
}

func (t Telegram) client(mem *session.StorageMemory, handler telegram.UpdateHandler, guard func(context.Context) error, onState func(telegram.ConnectionState)) *telegram.Client {
	return telegram.NewClient(t.AppID, t.AppHash, telegram.Options{SessionStorage: mem, NoUpdates: handler == nil, UpdateHandler: handler,
		Device:            telegram.DeviceConfig{DeviceModel: "Sakura-Bot hosted read-only worker", AppVersion: "3.0"},
		OnConnectionState: onState,
		Middlewares: []telegram.Middleware{telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
			return func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
				if e := guard(ctx); e != nil {
					return e
				}
				return next.Invoke(ctx, in, out)
			}
		}), mtproto.ObserveFloodWaits(opmetrics.UserBot)},
	})
}
func classify(e error) error {
	if e != nil {
		if tgerr.Is(e, "AUTH_KEY_UNREGISTERED", "AUTH_KEY_DUPLICATED", "USER_DEACTIVATED", "SESSION_REVOKED", "SESSION_EXPIRED") {
			return ErrReauth
		}
		if tgerr.Is(e, "CHANNEL_PRIVATE", "CHANNEL_INVALID", "CHAT_ADMIN_REQUIRED", "USER_NOT_PARTICIPANT") {
			return ErrProtected
		}
	}
	return e
}
func verifySelf(ctx context.Context, c *telegram.Client, expected int64) error {
	u, e := c.Self(ctx)
	if e != nil {
		return classify(e)
	}
	if u == nil || u.Bot || u.ID != expected {
		return ErrMismatch
	}
	return nil
}
func (t Telegram) Login(ctx context.Context, expected int64, d Dialog) error {
	var mem session.StorageMemory
	dispatcher := tg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(dispatcher)
	client := t.client(&mem, dispatcher, d.Guard, nil)
	return client.Run(ctx, func(ctx context.Context) error {
		_, e := client.QR().Auth(ctx, loggedIn, func(c context.Context, token qrlogin.Token) error {
			img, err := token.Image(1)
			if err != nil {
				return err
			}
			var data bytes.Buffer
			if err = png.Encode(&data, img); err != nil {
				return err
			}
			return d.ShowQR(c, data.Bytes(), token.Expires())
		})
		if tgerr.Is(e, "SESSION_PASSWORD_NEEDED") {
			for range 3 {
				_, e = client.Auth().PasswordWith(ctx, func(c context.Context, p *tg.AccountPassword) (*tg.InputCheckPasswordSRP, error) {
					algo, ok := p.CurrentAlgo.(*tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow)
					if !ok || len(algo.P) != 256 || len(p.SRPB) > 256 || len(p.SRPB) == 0 || len(algo.Salt1) > 128 || len(algo.Salt2) > 128 {
						return nil, ErrInput
					}
					if err := tdcrypto.CheckDH(algo.G, new(big.Int).SetBytes(algo.P)); err != nil {
						return nil, ErrInput
					}
					proof, err := d.SRP(c, SRPParameters{Salt1: algo.Salt1, Salt2: algo.Salt2, P: algo.P, G: algo.G, B: p.SRPB})
					if err != nil {
						return nil, err
					}
					return &tg.InputCheckPasswordSRP{SRPID: p.SRPID, A: proof.A, M1: proof.M1}, nil
				})
				if !errors.Is(e, auth.ErrPasswordInvalid) {
					break
				}
			}
		}
		if e != nil {
			return e
		}
		e = verifySelf(ctx, client, expected)
		if e == nil {
			var data []byte
			data, e = mem.Bytes(nil)
			if e == nil {
				e = d.Accept(ctx, data)
			}
		}
		if e != nil {
			_, _ = client.API().AuthLogOut(ctx)
		}
		return e
	})
}
func (t Telegram) run(ctx context.Context, a Access, fn func(context.Context, *tg.Client) error) ([]byte, error) {
	return t.runClient(ctx, a, func(c context.Context, client *telegram.Client) error { return fn(c, client.API()) })
}
func (t Telegram) runClient(ctx context.Context, a Access, fn func(context.Context, *telegram.Client) error) ([]byte, error) {
	if live := t.live; live != nil {
		if live.expected != a.Expected {
			return nil, ErrMismatch
		}
		if err := a.Guard(ctx); err != nil {
			return nil, err
		}
		work := context.WithValue(ctx, telegramOperationGuard{}, a.Guard)
		if err := fn(work, live.client); err != nil {
			return nil, classify(err)
		}
		if err := live.session.verify(work, live.client, a.Expected, false); err != nil {
			return nil, classify(err)
		}
		return live.session.bytes()
	}
	storage, e := newSessionCheckpoint(ctx, a)
	if e != nil {
		return nil, e
	}
	var ready atomic.Bool
	c := t.client(&storage.memory, nil, a.Guard, func(state telegram.ConnectionState) {
		ready.Store(state == telegram.ConnectionStateReady)
	})
	e = c.Run(ctx, func(ctx context.Context) error {
		if e := storage.verify(ctx, c, a.Expected, true); e != nil {
			return e
		}
		stop := a.observeConnection(ctx, ready.Load)
		defer stop()
		if err := fn(ctx, c); err != nil {
			return err
		}
		return storage.verify(ctx, c, a.Expected, false)
	})
	if e != nil {
		return nil, classify(e)
	}
	return storage.bytes()
}
func (t Telegram) Logout(ctx context.Context, a Access) error {
	_, e := t.run(ctx, a, func(ctx context.Context, api *tg.Client) error { _, e := api.AuthLogOut(ctx); return e })
	return e
}

func verifiedChannel(ctx context.Context, api *tg.Client, chat tenant.ManagedChat, peer Peer, invite string) (Peer, error) {
	kind, rawID := mtproto.ParseMarkedPeerID(chat.TelegramChatID)
	if kind != mtproto.PeerKindChannel || rawID <= 0 {
		return Peer{}, ErrProtected
	}
	if peer.ID != rawID || peer.Hash == 0 {
		peer = Peer{}
		if chat.Username != "" {
			res, e := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: strings.TrimPrefix(chat.Username, "@")})
			if e != nil && !tgerr.Is(e, "USERNAME_NOT_OCCUPIED", "USERNAME_INVALID") {
				return peer, classify(e)
			}
			if res != nil {
				for _, v := range res.Chats {
					if ch, ok := v.(*tg.Channel); ok && ch.ID == rawID && !ch.Min {
						if hash, ok := ch.GetAccessHash(); ok {
							peer = Peer{ch.ID, hash}
						}
					}
				}
			}
		}
		if peer.Hash == 0 && invite != "" {
			v, e := api.MessagesCheckChatInvite(ctx, invite)
			if e != nil {
				return peer, classify(e)
			}
			if joined, ok := v.(*tg.ChatInviteAlready); ok {
				if ch, ok := joined.Chat.(*tg.Channel); ok && ch.ID == rawID && !ch.Min {
					if hash, ok := ch.GetAccessHash(); ok {
						peer = Peer{ch.ID, hash}
					}
				}
			}
		}
	}
	if peer.Hash == 0 {
		return Peer{}, ErrProtected
	}
	res, e := api.ChannelsGetChannels(ctx, []tg.InputChannelClass{&tg.InputChannel{ChannelID: rawID, AccessHash: peer.Hash}})
	if e != nil {
		return Peer{}, classify(e)
	}
	for _, v := range res.GetChats() {
		ch, ok := v.(*tg.Channel)
		if !ok || ch.ID != rawID {
			continue
		}
		rights, admin := ch.GetAdminRights()
		if ch.Min || ch.Left || !ch.Broadcast || ch.Noforwards || ch.Restricted || (!ch.Creator && (!admin || rights.Zero())) {
			return Peer{}, ErrProtected
		}
		if hash, ok := ch.GetAccessHash(); ok {
			peer.Hash = hash
		}
		return peer, nil
	}
	return Peer{}, ErrProtected
}
func (t Telegram) Read(ctx context.Context, a Access, chat tenant.ManagedChat, cached Peer, j Job) (Page, []byte, error) {
	bound, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var result Page
	newsession, e := t.run(bound, a, func(ctx context.Context, api *tg.Client) error {
		var err error
		result, err = readAuthorizedPage(ctx, api, chat, cached, j)
		return err
	})
	if e != nil {
		return Page{}, nil, e
	}
	return result, newsession, nil
}

func readAuthorizedPage(ctx context.Context, api *tg.Client, chat tenant.ManagedChat, cached Peer, j Job) (Page, error) {
	var result Page
	peer, e := verifiedChannel(ctx, api, chat, cached, j.invite)
	if e != nil {
		return Page{}, e
	}
	limit := min(PageSize, j.Max-j.Seen)
	if limit <= 0 {
		return Page{}, ErrInput
	}
	res, e := api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: &tg.InputPeerChannel{ChannelID: peer.ID, AccessHash: peer.Hash}, OffsetID: j.Offset, Limit: limit})
	if e != nil {
		return Page{}, classify(e)
	}
	d, ok := res.AsModified()
	if !ok {
		return Page{}, ErrInput
	}
	items := d.GetMessages()
	if len(items) > limit {
		return Page{}, ErrInput
	}
	result = Page{Peer: peer, Done: len(items) < limit}
	for _, raw := range items {
		result.Seen++
		id := raw.GetID()
		if id > 0 && (result.Offset == 0 || id < result.Offset) {
			result.Offset = id
		}
		msg, ok := raw.(*tg.Message)
		if !ok {
			continue
		}
		p, ok := msg.PeerID.(*tg.PeerChannel)
		if !ok || p.ChannelID != peer.ID {
			return Page{}, ErrProtected
		}
		if int64(msg.Date) < j.Since {
			result.Done = true
			break
		}
		if msg.Noforwards || len(msg.RestrictionReason) > 0 || !msg.Post || msg.Message == "" || len(msg.Message) > vectorstore.MaxTextBytes {
			continue
		}
		result.Items = append(result.Items, knowledgearchive.Mutation{MessageID: int64(msg.ID), PublishedAt: int64(msg.Date), ChangedAt: int64(max(msg.Date, msg.EditDate)), Text: msg.Message})
	}
	// Revalidate the channel rights and content-protection flag after a page was fetched.
	if _, e = verifiedChannel(ctx, api, chat, peer, ""); e != nil {
		return Page{}, e
	}
	return result, nil
}
