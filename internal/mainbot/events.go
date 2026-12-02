// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package mainbot

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/botcmd"
	"github.com/Sakura520222/Sakura-Bot/internal/forwarding"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/poll"
	"github.com/Sakura520222/Sakura-Bot/internal/rag"
	"github.com/Sakura520222/Sakura-Bot/internal/submission"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/welcome"
	"github.com/Sakura520222/Sakura-Bot/internal/wiki"
	"golang.org/x/sync/errgroup"
)

const eventShards = 8

type eventQueue struct {
	ctx   context.Context
	log   *slog.Logger
	lanes [eventShards]chan func(context.Context)
}

func newEventQueue(ctx context.Context, group *errgroup.Group, logger *slog.Logger) *eventQueue {
	q := &eventQueue{ctx: ctx, log: logger}
	for i := range q.lanes {
		lane := make(chan func(context.Context), 32)
		q.lanes[i] = lane
		group.Go(func() error {
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return nil
				case job := <-lane:
					job(ctx)
				}
			}
			return nil
		})
	}
	return q
}

// submit preserves event order within a peer and applies backpressure to the
// Telegram transport when a shard is full.
func (q *eventQueue) submit(eventCtx context.Context, peerID int64, job func(context.Context)) {
	if mtproto.IsWebhookDelivery(eventCtx) {
		if eventCtx.Err() == nil && q.ctx.Err() == nil {
			job(eventCtx)
		}
		return
	}
	trace, account := logging.TraceID(eventCtx), logging.AccountID(eventCtx)
	if trace == "" {
		trace = logging.NewTraceID()
	}
	if account == "" {
		account = "main"
	}
	run := func(ctx context.Context) {
		ctx = logging.WithOperation(ctx, trace, account)
		defer func() {
			if err := recover(); err != nil {
				q.log.ErrorContext(ctx, "处理 Telegram 事件时发生 panic", "panic_type", fmt.Sprintf("%T", err))
			}
		}()
		job(ctx)
	}
	select {
	case q.lanes[uint64(peerID)%eventShards] <- run:
	case <-q.ctx.Done():
	case <-eventCtx.Done():
	}
}

func bindMessages(
	queue *eventQueue, bot, user *mtproto.Dispatcher, userClient func() mtproto.Messenger,
	router *botcmd.Router, ragHandler *rag.Handler, forward *forwarding.Service,
	polls *poll.Service, welcomes *welcome.Handler, wikiRuntime *wiki.Runtime, onboarding *chatOnboarding,
	knowledge channelKnowledgeEvents,
	managedPrivate func(context.Context, *mtproto.IncomingMessage) bool,
) {
	if onboarding != nil {
		bot.OnChatShared(func(ctx context.Context, ev mtproto.ChatSharedEvent) {
			queue.submit(ctx, ev.TelegramUserID, func(ctx context.Context) { onboarding.recordSelection(ctx, ev) })
		})
	}
	bot.OnNewMessage(func(ctx context.Context, msg *mtproto.IncomingMessage) {
		if msg == nil {
			return
		}
		// A sender in the same event stripe can be waiting for this update.
		// Deliver the signal outside the queue after verifying its discussion.
		if knowledge.legacy == nil {
			polls.NotifyDiscussionMessage(msg)
		} else if msg.FwdFrom != nil {
			knowledge.legacy.observe(msg.ChatID, msg.ChatUsername)
			knowledge.legacy.observeDiscussion(ctx, msg)
			if knowledge.legacy.allow(ctx, msg.ChatID) && (msg.FwdFrom.FromID == 0 || knowledge.legacy.allow(ctx, msg.FwdFrom.FromID)) {
				polls.NotifyDiscussionMessage(msg)
			}
		}
		queue.submit(ctx, msg.ChatID, func(ctx context.Context) {
			if knowledge.saas && botingress.IsNativeAgentStart(msg) {
				return
			}
			if managedPrivate != nil && managedPrivate(ctx, msg) {
				return
			}
			if onboarding != nil && onboarding.handleStart(ctx, msg) {
				return
			}
			if !knowledge.message(ctx, msg, true, false) {
				return
			}
			router.HandleMessage(ctx, msg)
			welcomes.HandleDiscussionMessage(ctx, msg)
			if mtproto.IsWebhookDelivery(ctx) && msg.IsBroadcast {
				wikiRuntime.HandleMessage(ctx, msg)
			}
			if userClient() == nil {
				ragHandler.HandleIncomingMessage(ctx, msg)
				forward.HandleIncomingMessage(ctx, msg)
			}
		})
	})
	bot.OnMessageEdited(func(ctx context.Context, msg *mtproto.IncomingMessage) {
		if msg != nil {
			queue.submit(ctx, msg.ChatID, func(ctx context.Context) {
				if knowledge.message(ctx, msg, true, true) {
					if mtproto.IsWebhookDelivery(ctx) && msg.IsBroadcast {
						wikiRuntime.HandleMessage(ctx, msg)
					}
					if userClient() == nil {
						ragHandler.HandleIncomingMessage(ctx, msg)
					}
				}
			})
		}
	})
	bot.OnMessageDeleted(func(ctx context.Context, ev mtproto.DeletedMessagesEvent) {
		queue.submit(ctx, ev.ChatID, func(ctx context.Context) {
			if knowledge.deleted(ctx, ev, true) && userClient() == nil {
				ragHandler.HandleDeletedEvent(ctx, ev)
			}
		})
	})
	if user == nil {
		return
	}
	user.OnNewMessage(func(ctx context.Context, msg *mtproto.IncomingMessage) {
		if msg != nil {
			queue.submit(logging.WithOperation(ctx, "", "userbot"), msg.ChatID, func(ctx context.Context) {
				if !knowledge.message(ctx, msg, false, false) {
					return
				}
				ragHandler.HandleIncomingMessage(ctx, msg)
				forward.HandleIncomingMessage(ctx, msg)
				wikiRuntime.HandleMessage(ctx, msg)
			})
		}
	})
	user.OnMessageEdited(func(ctx context.Context, msg *mtproto.IncomingMessage) {
		if msg != nil {
			queue.submit(logging.WithOperation(ctx, "", "userbot"), msg.ChatID, func(ctx context.Context) {
				if !knowledge.message(ctx, msg, false, true) {
					return
				}
				ragHandler.HandleIncomingMessage(ctx, msg)
				wikiRuntime.HandleMessage(ctx, msg)
			})
		}
	})
	user.OnMessageDeleted(func(ctx context.Context, ev mtproto.DeletedMessagesEvent) {
		queue.submit(logging.WithOperation(ctx, "", "userbot"), ev.ChatID, func(ctx context.Context) {
			if !knowledge.deleted(ctx, ev, false) {
				return
			}
			ragHandler.HandleDeletedEvent(ctx, ev)
			wikiRuntime.HandleDelete(ctx, ev)
		})
	})
}

func bindCallbacks(
	queue *eventQueue, dispatcher *mtproto.Dispatcher, bot mtproto.Messenger,
	router *botcmd.Router, welcomes *welcome.Handler, polls *poll.Service,
	requests *submission.RequestService, reviews *submission.ReviewService, wikiRuntime *wiki.Runtime, legacy *legacyOwnership,
) {
	dispatcher.OnCallbackQuery(func(ctx context.Context, ev mtproto.CallbackEvent) {
		data := ev.DataString()
		if legacy != nil && (strings.HasPrefix(data, "ag_y_") || strings.HasPrefix(data, "ag_n_") || !legacy.allow(ctx, ev.ChatID)) {
			return
		}
		submit := func(ctx context.Context, id int64, job func(context.Context)) {
			queue.submit(ctx, id, func(work context.Context) {
				if legacy.allow(work, id) {
					job(work)
				}
			})
		}
		switch {
		case strings.HasPrefix(data, "sg:"):
			// Guard owns its own callback registration.
			return
		case strings.HasPrefix(data, botcmd.MenuCallbackPrefix+":"):
			submit(ctx, ev.ChatID, func(ctx context.Context) { _ = router.HandleMenuCallback(ctx, ev) })
		case strings.HasPrefix(data, "req_summary:"):
			submit(ctx, ev.ChatID, func(ctx context.Context) { _ = welcomes.HandleSummaryRequestCallback(ctx, ev) })
		case strings.HasPrefix(data, "request_regen_"):
			submit(ctx, ev.ChatID, func(ctx context.Context) { _ = polls.HandleVoteRegenRequestCallback(ctx, bot, ev) })
		case strings.HasPrefix(data, "regen_poll_"):
			submit(ctx, ev.ChatID, func(ctx context.Context) { _ = polls.HandleAdminRegenCallback(ctx, bot, ev) })
		case strings.HasPrefix(data, "confirm_summary_"), strings.HasPrefix(data, "reject_summary_"):
			submit(ctx, ev.ChatID, func(ctx context.Context) { _ = requests.HandleCallback(ctx, ev) })
		case strings.HasPrefix(data, "submission_"):
			submit(ctx, ev.ChatID, func(ctx context.Context) { _ = reviews.HandleCallback(ctx, ev) })
		default:
			submit(ctx, ev.ChatID, func(ctx context.Context) { wikiRuntime.HandleCallback(ctx, ev) })
		}
	})
}
