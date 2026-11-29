// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/submission"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/ratelimit"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func (r *Runtime) ResolveSubmissionTarget(ctx context.Context, ref string) (int64, error) {
	if id, ok := tenant.ParseTelegramChatID(ref); ok {
		if _, _, err := tenant.ChannelIDs(strconv.FormatInt(id, 10)); err == nil {
			return id, nil
		}
	}
	name := distribution.PublicChannelUsername(ref)
	if name == "" {
		return 0, db.ErrSubmissionTarget
	}
	chat, err := r.api.GetChat(ctx, r.token, "@"+name)
	if err != nil {
		return 0, err
	}
	if chat == nil || chat.Type != models.ChatTypeChannel || chat.ID >= 0 {
		return 0, db.ErrSubmissionTarget
	}
	return chat.ID, nil
}

type submissionTelegramReceipt struct {
	ID int64 `json:"message_id"`
}

// SendReviewedSubmission sends the approved payload through the shared Bot API
// limiter. Each request is attempted once because a lost receipt cannot prove
// that Telegram rejected the message.
func (r *Runtime) SendReviewedSubmission(ctx context.Context, sub db.Submission, chat int64) (string, string, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return "", "", err
	}
	if sub.Status != "approved" || chat >= 0 {
		return "", "", db.ErrSubmissionInput
	}
	uploads := submission.DecodeSubmissionMedia(sub.MediaFiles)
	if len(uploads) != len(sub.MediaFiles) {
		return "", "", errors.New("submission attachment unavailable")
	}
	caption := submission.BuildPublishCaption(sub)
	text, spans := mtproto.ParseMarkdownSpans(caption)
	var first int64
	if len(uploads) > 0 {
		mediaCaption := ""
		if mtproto.UTF16Len(text) <= 1024 {
			mediaCaption, caption = text, ""
		}
		first, err = r.sendSubmissionAttachments(ctx, tc.TenantID, chat, uploads, mediaCaption, distribution.BotAPIEntities(spans))
		if err != nil {
			return "", "", err
		}
	}
	for _, chunk := range mtproto.SplitMessageSmart(caption, 4096, true) {
		text, spans := mtproto.ParseMarkdownSpans(chunk)
		if strings.TrimSpace(text) == "" {
			continue
		}
		var receipt submissionTelegramReceipt
		if err := r.waitSubmissionSend(ctx, tc.TenantID, chat, 1); err != nil {
			return "", "", err
		}
		args := map[string]any{"chat_id": chat, "text": text, "entities": distribution.BotAPIEntities(spans),
			"link_preview_options": map[string]bool{"is_disabled": true}}
		if err := r.api.CallMethodOnce(ctx, r.token, "sendMessage", args, &receipt); err != nil {
			r.submissionFloodWait(ctx, chat, err)
			return "", "", err
		}
		if receipt.ID <= 0 {
			return "", "", errors.New("submission publish receipt missing")
		}
		if first == 0 {
			first = receipt.ID
		}
	}
	if first == 0 {
		return "", "", errors.New("submission publish receipt missing")
	}
	if info, err := r.api.GetChat(ctx, r.token, chat); err == nil && info != nil && info.Username != "" {
		return "@" + info.Username, fmt.Sprintf("https://t.me/%s/%d", info.Username, first), nil
	}
	return strconv.FormatInt(chat, 10), "", nil
}

func (r *Runtime) waitSubmissionSend(ctx context.Context, tid string, chat int64, units int) error {
	for {
		wait, err := r.reserveSend(ctx, tid, chat, ratelimit.PriorityBackground, units)
		if err != nil || wait <= 0 {
			return err
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (r *Runtime) submissionFloodWait(ctx context.Context, chat int64, err error) {
	if out := distError(err, true, 0); out.Code == "telegram_429" {
		_ = r.floodWait(ctx, chat, out.Delay)
	}
}

func submissionUploadKind(upload mtproto.MediaUpload) string {
	if !upload.ForceDocument {
		mimeType := strings.ToLower(strings.TrimSpace(upload.MimeType))
		if mimeType == "" {
			mimeType = http.DetectContentType(upload.Data)
		}
		switch {
		case strings.HasPrefix(mimeType, "image/") && mimeType != "image/gif":
			return "photo"
		case strings.HasPrefix(mimeType, "video/"):
			return "video"
		case strings.HasPrefix(mimeType, "audio/"):
			return "audio"
		}
	}
	return "document"
}

func (r *Runtime) sendSubmissionAttachments(ctx context.Context, tid string, chat int64, uploads []mtproto.MediaUpload, caption string, entities []models.MessageEntity) (int64, error) {
	var first int64
	for start := 0; start < len(uploads); {
		kind := submissionUploadKind(uploads[start])
		end := start + 1
		for end < len(uploads) && end-start < 10 {
			next := submissionUploadKind(uploads[end])
			if next != kind && !((kind == "photo" || kind == "video") && (next == "photo" || next == "video")) {
				break
			}
			end++
		}
		args := map[string]any{"chat_id": chat}
		parts := make([]tg.MultipartFile, 0, end-start)
		media := make([]map[string]any, 0, end-start)
		for i, upload := range uploads[start:end] {
			field := "attachment" + strconv.Itoa(i)
			file := path.Base(strings.ReplaceAll(upload.FileName, "\\", "/"))
			parts = append(parts, tg.MultipartFile{Field: field, Name: file, Size: int64(len(upload.Data)),
				Read: func(context.Context) ([]byte, error) { return upload.Data, nil }})
			item := map[string]any{"type": submissionUploadKind(upload), "media": "attach://" + field}
			if start == 0 && i == 0 && caption != "" {
				item["caption"], item["caption_entities"] = caption, entities
			}
			media = append(media, item)
		}
		if err := r.waitSubmissionSend(ctx, tid, chat, len(parts)); err != nil {
			return 0, err
		}
		var receipts []submissionTelegramReceipt
		var err error
		if len(parts) == 1 {
			parts[0].Field = kind
			if text, ok := media[0]["caption"]; ok {
				args["caption"], args["caption_entities"] = text, entities
			}
			name := map[string]string{"photo": "sendPhoto", "video": "sendVideo", "audio": "sendAudio", "document": "sendDocument"}[kind]
			var receipt submissionTelegramReceipt
			err = r.api.CallMultipartOnce(ctx, r.token, name, args, parts, &receipt)
			receipts = []submissionTelegramReceipt{receipt}
		} else {
			args["media"] = media
			err = r.api.CallMultipartOnce(ctx, r.token, "sendMediaGroup", args, parts, &receipts)
		}
		if err != nil {
			r.submissionFloodWait(ctx, chat, err)
			return 0, err
		}
		if len(receipts) != len(parts) {
			return 0, errors.New("submission attachment receipts incomplete")
		}
		for _, receipt := range receipts {
			if receipt.ID <= 0 {
				return 0, errors.New("submission attachment receipt missing")
			}
			if first == 0 {
				first = receipt.ID
			}
		}
		start = end
	}
	return first, nil
}
