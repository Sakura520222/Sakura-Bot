// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package botingress

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/mediaassets"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func (r *Runtime) UseForwardingMedia(store *mediaassets.Store) {
	r.forwardingMedia = store
}

func (r *Runtime) prepareExternalAssets(ctx context.Context, b distribution.Batch) (map[int64]mediaassets.Asset, distribution.Outcome) {
	if b.Publish && len(b.Items) > 1 && !externalAlbumSupported(b.Items) {
		return nil, distribution.Outcome{Status: "blocked", Code: "external_media_unsupported"}
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: b.Rule.Tenant, CommunityID: b.Rule.Community})
	assets := make(map[int64]mediaassets.Asset, len(b.Items))
	for _, m := range b.Items {
		c := m.Desired
		same := distribution.SameSourceMedia(c, m.Applied)
		if !b.Publish && !(same && captionEditable(c, m.Applied)) && !replacementSupported(c.Kind) {
			return nil, distribution.Outcome{Status: "blocked", Code: "unsupported_edit"}
		}
		if same {
			continue
		}
		if r.forwardingMedia == nil || m.MediaAsset == "" {
			return nil, distribution.Outcome{Status: "blocked", Code: "external_media_unavailable"}
		}
		a, err := r.forwardingMedia.ForwardingAsset(ctx, b.Rule.Community, m.MediaAsset)
		if err != nil {
			return nil, distribution.Outcome{Status: "pending", Code: "external_media_unavailable", Delay: 10 * time.Second, CountFailure: true}
		}
		if a.Size <= 0 || a.Size > distribution.ExternalMediaLimit(c.Kind) {
			return nil, distribution.Outcome{Status: "blocked", Code: "external_media_too_large"}
		}
		if f := b.Rule.Filters; f != nil && f.MaxMediaBytes > 0 && a.Size > f.MaxMediaBytes {
			return nil, distribution.Outcome{Status: "blocked", Code: "filter_media_size"}
		}
		assets[m.SourceID] = a
	}
	return assets, distribution.Outcome{}
}

func externalAlbumSupported(items []distribution.Mapping) bool {
	switch items[0].Desired.Kind {
	case "audio", "document":
		for _, item := range items {
			if item.Desired.Kind != items[0].Desired.Kind {
				return false
			}
		}
		return true
	case "photo", "video":
		for _, item := range items {
			if item.Desired.Kind != "photo" && item.Desired.Kind != "video" {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func captionEditable(desired, applied distribution.Content) bool {
	return applied.Media.File != "" &&
		desired.Kind != "sticker" && desired.Kind != "video_note" && desired.Spoiler == applied.Spoiler
}

func replacementSupported(kind string) bool {
	switch kind {
	case "photo", "video", "audio", "document", "animation":
		return true
	default:
		return false
	}
}

func (r *Runtime) deliverExternalMedia(ctx context.Context, b distribution.Batch, assets map[int64]mediaassets.Asset, uploaded map[int64]string) distribution.Outcome {
	if !b.Publish {
		return r.editExternalMedia(ctx, b, assets, uploaded)
	}
	if len(b.Items) > 1 {
		return r.publishExternalAlbum(ctx, b, assets, uploaded)
	}
	m := b.Items[0]
	kind := m.Desired.Kind
	method := deliveryMediaMethod(kind)
	file := uploaded[m.SourceID]
	asset := assets[m.SourceID]
	if method == "" || (file == "" && asset.ID == "") {
		return distribution.Outcome{Status: "blocked", Code: "external_media_unsupported"}
	}
	args := externalCaption(m.Desired, true)
	args["chat_id"] = b.Rule.TargetChat
	if b.ReplyTarget > 0 {
		args["reply_parameters"] = map[string]any{"message_id": b.ReplyTarget, "allow_sending_without_reply": true}
	}
	var raw json.RawMessage
	var err error
	if file != "" {
		args[kind] = file
		err = r.api.CallMethodOnce(ctx, r.token, method, args, &raw)
	} else {
		err = r.api.CallMultipartOnce(ctx, r.token, method, args, []tg.MultipartFile{r.externalPart(kind, asset)}, &raw)
	}
	if err != nil {
		return distError(err, true, m.Attempts)
	}
	return externalMediaReceipts(b, []json.RawMessage{raw})
}

func deliveryMediaMethod(kind string) string {
	switch kind {
	case "photo":
		return "sendPhoto"
	case "video":
		return "sendVideo"
	case "document":
		return "sendDocument"
	case "audio":
		return "sendAudio"
	case "animation":
		return "sendAnimation"
	case "voice":
		return "sendVoice"
	case "sticker":
		return "sendSticker"
	case "video_note":
		return "sendVideoNote"
	default:
		return ""
	}
}

func (r *Runtime) publishExternalAlbum(ctx context.Context, b distribution.Batch, assets map[int64]mediaassets.Asset, uploaded map[int64]string) distribution.Outcome {
	if !externalAlbumSupported(b.Items) {
		return distribution.Outcome{Status: "blocked", Code: "external_media_unsupported"}
	}
	input := make([]map[string]any, 0, len(b.Items))
	files := make([]tg.MultipartFile, 0, len(b.Items))
	for i, m := range b.Items {
		media := externalCaption(m.Desired, true)
		media["type"] = m.Desired.Kind
		if file := uploaded[m.SourceID]; file != "" {
			media["media"] = file
			input = append(input, media)
			continue
		}
		a := assets[m.SourceID]
		if a.ID == "" {
			return distribution.Outcome{Status: "blocked", Code: "external_media_unavailable"}
		}
		field := "attachment" + strconv.Itoa(i)
		media["media"] = "attach://" + field
		input = append(input, media)
		files = append(files, r.externalPart(field, a))
	}
	args := map[string]any{"chat_id": b.Rule.TargetChat, "media": input}
	var raw []json.RawMessage
	var err error
	if len(files) == 0 {
		err = r.api.CallMethodOnce(ctx, r.token, "sendMediaGroup", args, &raw)
	} else {
		err = r.api.CallMultipartOnce(ctx, r.token, "sendMediaGroup", args, files, &raw)
	}
	if err != nil {
		return distError(err, true, b.Items[0].Attempts)
	}
	return externalMediaReceipts(b, raw)
}

func (r *Runtime) editExternalMedia(ctx context.Context, b distribution.Batch, assets map[int64]mediaassets.Asset, uploaded map[int64]string) distribution.Outcome {
	m := b.Items[0]
	c := m.Desired
	same := distribution.SameSourceMedia(c, m.Applied)
	if same {
		c.Media = m.Applied.Media
	}
	if r.targetReader != nil {
		if outcome := r.verifyDistributionTarget(ctx, b.Rule, m, c, "sent"); outcome.Status != "" {
			return outcome
		}
	}
	args := map[string]any{"chat_id": b.Rule.TargetChat, "message_id": m.TargetID}
	var raw json.RawMessage
	if same && captionEditable(c, m.Applied) {
		for key, value := range externalCaption(c, false) {
			args[key] = value
		}
		if err := r.api.CallMethodOnce(ctx, r.token, "editMessageCaption", args, &raw); err != nil {
			var bad *tg.BadRequestError
			if errors.As(err, &bad) && strings.Contains(strings.ToLower(bad.Description), "message is not modified") {
				return distribution.Outcome{Status: "sent", Applied: []distribution.Content{c}}
			}
			return distError(err, false, m.Attempts)
		}
		return externalMediaReceipts(b, []json.RawMessage{raw})
	}
	if !replacementSupported(c.Kind) {
		return distribution.Outcome{Status: "blocked", Code: "unsupported_edit"}
	}
	input := externalCaption(c, true)
	input["type"] = c.Kind
	args["media"] = input
	var err error
	if same {
		input["media"] = c.Media.File
		err = r.api.CallMethodOnce(ctx, r.token, "editMessageMedia", args, &raw)
	} else if file := uploaded[m.SourceID]; file != "" {
		input["media"] = file
		err = r.api.CallMethodOnce(ctx, r.token, "editMessageMedia", args, &raw)
	} else if asset := assets[m.SourceID]; asset.ID != "" {
		input["media"] = "attach://attachment"
		err = r.api.CallMultipartOnce(ctx, r.token, "editMessageMedia", args, []tg.MultipartFile{r.externalPart("attachment", asset)}, &raw)
	} else {
		return distribution.Outcome{Status: "blocked", Code: "external_media_unavailable"}
	}
	if err != nil {
		return distError(err, !same, m.Attempts)
	}
	return externalMediaReceipts(b, []json.RawMessage{raw})
}

func externalCaption(c distribution.Content, withSpoiler bool) map[string]any {
	if c.Kind == "sticker" || c.Kind == "video_note" {
		return map[string]any{}
	}
	args := map[string]any{"caption": c.Text}
	if len(c.Entities) != 0 {
		args["caption_entities"] = c.Entities
	}
	if c.SupportsCaptionPresentation() {
		args["show_caption_above_media"] = c.CaptionAbove
		if withSpoiler {
			args["has_spoiler"] = c.Spoiler
		}
	}
	return args
}

func (r *Runtime) externalPart(field string, a mediaassets.Asset) tg.MultipartFile {
	return tg.MultipartFile{Field: field, Name: a.Name, Size: a.Size, Read: func(ctx context.Context) ([]byte, error) {
		return r.forwardingMedia.ReadForwarding(ctx, a)
	}}
}

func externalMediaReceipts(b distribution.Batch, raw []json.RawMessage) distribution.Outcome {
	uncertain := distribution.Outcome{Status: "unknown", Code: "partial_or_missing_receipt"}
	if len(raw) != len(b.Items) {
		return uncertain
	}
	out := distribution.Outcome{Status: "sent"}
	var previous int64
	var album string
	for i, result := range raw {
		m := b.Items[i]
		applied, ok := distribution.DecodeReceipt(result, b.Rule.TargetChat)
		if !ok || applied.Kind != m.Desired.Kind || applied.Media.File == "" || applied.ID <= previous ||
			(!b.Publish && applied.ID != m.TargetID) {
			return uncertain
		}
		if len(b.Items) > 1 {
			if applied.Album == "" || (album != "" && album != applied.Album) {
				return uncertain
			}
			album = applied.Album
		}
		applied.Media.Origin = m.Desired.Media.Unique
		previous = applied.ID
		out.IDs = append(out.IDs, applied.ID)
		out.Applied = append(out.Applied, applied)
	}
	return out
}
