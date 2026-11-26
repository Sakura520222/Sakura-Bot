package botingress

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
)

func distributionRightsOutcome(err error, attempts int) distribution.Outcome {
	if errors.Is(err, ErrProtectedChannel) {
		return distribution.Outcome{Status: "blocked", Code: "protected_content"}
	}
	if errors.Is(err, ErrDistributionRights) {
		return distribution.Outcome{Status: "blocked", Code: "bot_rights"}
	}
	return distError(err, false, attempts)
}

func (r *Runtime) prepareSmart(ctx context.Context, b *distribution.Batch) distribution.Outcome {
	if r.smartRewrite == nil {
		return distribution.Outcome{Status: "blocked", Code: "smart_authorization"}
	}
	if b.Rule.External == nil && b.Publish && b.Items[0].Album != "" && albumHasCaption(*b) {
		for _, m := range b.Items {
			switch m.Desired.Kind {
			case "photo", "video", "document", "audio":
			default:
				return distribution.Outcome{Status: "blocked", Code: "smart_media_unavailable"}
			}
			if m.Desired.Media.File == "" || strings.ContainsAny(m.Desired.Media.File, "/: \t\n\r") {
				return distribution.Outcome{Status: "blocked", Code: "smart_media_unavailable"}
			}
		}
	}
	work, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	err := r.distribution.PrepareSmart(work, b, func(c context.Context, rule distribution.Rule, source distribution.Content, key string, verify func(context.Context) error) (string, error) {
		return r.smartRewrite(c, rule, source, key, func(call context.Context) error {
			if err := r.checkRuleDistribution(call, rule, false); err != nil {
				return err
			}
			return verify(call)
		})
	})
	switch {
	case err == nil:
		return distribution.Outcome{}
	case errors.Is(err, ErrProtectedChannel), errors.Is(err, ErrDistributionRights):
		return distributionRightsOutcome(err, b.Items[0].Attempts)
	case errors.Is(err, distribution.ErrSmartOutput):
		return distribution.Outcome{Status: "blocked", Code: "smart_output_invalid"}
	case errors.Is(err, distribution.ErrSmartLimit):
		return distribution.Outcome{Status: "blocked", Code: "smart_daily_limit"}
	case errors.Is(err, distribution.ErrSmartConsent), errors.Is(err, billing.ErrAIDisabled), errors.Is(err, billing.ErrPriceChanged), errors.Is(err, billing.ErrUnpricedModel), errors.Is(err, billing.ErrBYOKNotFound), errors.Is(err, billing.ErrInferenceConfig):
		return distribution.Outcome{Status: "blocked", Code: "smart_authorization"}
	case errors.Is(err, billing.ErrInsufficientBalance), errors.Is(err, billing.ErrSubscriptionReadOnly):
		return distribution.Outcome{Status: "blocked", Code: "smart_billing"}
	case errors.Is(err, billing.ErrInflightLimitExceeded):
		return distribution.Outcome{Status: "pending", Delay: 5 * time.Second, CountFailure: true, Code: "smart_billing"}
	case errors.Is(err, distribution.ErrSmartUnconfirmed), errors.Is(err, billing.ErrCallAlreadyClaimed), errors.Is(err, billing.ErrInferenceProvider), errors.Is(err, billing.ErrAwaitingReview), errors.Is(err, billing.ErrInferenceAccounting):
		return distribution.Outcome{Status: "blocked", Code: "smart_result_unconfirmed"}
	default:
		return distribution.Outcome{Status: "pending", Delay: time.Second, CountFailure: true, Code: "smart_unavailable"}
	}
}
func albumHasCaption(b distribution.Batch) bool {
	for _, m := range b.Items {
		if m.Desired.Text != "" {
			return true
		}
	}
	return false
}

func (r *Runtime) publishSmart(ctx context.Context, b distribution.Batch) distribution.Outcome {
	m := b.Items[0]
	if m.Album != "" && !albumHasCaption(b) || m.Album == "" && m.Desired.Text == "" {
		b.Rule.Mode = "copy"
		return r.deliver(ctx, b)
	}
	type receipt struct {
		ID int64 `json:"message_id"`
	}
	args := map[string]any{"chat_id": b.Rule.TargetChat}
	if b.ReplyTarget > 0 {
		args["reply_parameters"] = map[string]any{"message_id": b.ReplyTarget, "allow_sending_without_reply": true}
	}
	if m.Album != "" {
		media := make([]map[string]any, 0, len(b.Items))
		for _, item := range b.Items {
			d := item.Desired
			entry := map[string]any{"type": d.Kind, "media": d.Media.File, "caption": d.Text}
			if d.Spoiler {
				entry["has_spoiler"] = true
			}
			if d.CaptionAbove {
				entry["show_caption_above_media"] = true
			}
			media = append(media, entry)
		}
		args["media"] = media
		var receipts []receipt
		if err := r.api.CallMethodOnce(ctx, r.token, "sendMediaGroup", args, &receipts); err != nil {
			return distError(err, true, m.Attempts)
		}
		ids := make([]int64, len(receipts))
		for i, res := range receipts {
			ids[i] = res.ID
		}
		return distribution.Outcome{Status: "sent", IDs: ids}
	}
	method := "sendMessage"
	if m.Desired.Kind == "text" {
		args["text"] = m.Desired.Text
		args["link_preview_options"] = map[string]bool{"is_disabled": true}
	} else {
		method = "copyMessage"
		args["from_chat_id"], args["message_id"], args["caption"] = b.Rule.SourceChat, m.SourceID, m.Desired.Text
	}
	var res receipt
	if err := r.api.CallMethodOnce(ctx, r.token, method, args, &res); err != nil {
		return distError(err, true, m.Attempts)
	}
	return distribution.Outcome{Status: "sent", IDs: []int64{res.ID}}
}
