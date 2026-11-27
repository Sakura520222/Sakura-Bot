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
		if !canPublishPreparedAlbum(b.Items) {
			return distribution.Outcome{Status: "blocked", Code: "smart_media_unavailable"}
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

func canPublishPreparedAlbum(items []distribution.Mapping) bool {
	if len(items) == 0 || !externalAlbumSupported(items) {
		return false
	}
	for _, m := range items {
		if !preparedFileID(m.Desired.Media.File) {
			return false
		}
	}
	return true
}

func preparedFileID(file string) bool {
	return file != "" && !strings.ContainsAny(file, "/: \t\n\r")
}

func (r *Runtime) reviewPublicationAvailable(b distribution.Batch) distribution.Outcome {
	if b.Rule.Mode == "native" {
		if r.targetReader == nil {
			return distribution.Outcome{Status: "blocked", Code: "review_source_unavailable"}
		}
		return distribution.Outcome{}
	}
	ready := canPublishPreparedAlbum(b.Items)
	if len(b.Items) == 1 {
		content := b.Items[0].Desired
		ready = content.Kind == "text" || deliveryMediaMethod(content.Kind) != "" && preparedFileID(content.Media.File)
	}
	if !ready {
		return distribution.Outcome{Status: "blocked", Code: "review_media_unavailable"}
	}
	return distribution.Outcome{}
}

func (r *Runtime) publishPreparedCopy(ctx context.Context, b distribution.Batch) distribution.Outcome {
	m := b.Items[0]
	if !b.Rule.RequiresReview() && !b.OutputTransformed && !albumHasCaption(b) {
		b.Rule.Mode = "copy"
		return r.deliver(ctx, b)
	}
	if m.Desired.Kind == "text" {
		return r.publishDistributionText(ctx, b)
	}
	type receipt struct {
		ID int64 `json:"message_id"`
	}
	args := map[string]any{"chat_id": b.Rule.TargetChat}
	if b.ReplyTarget > 0 {
		args["reply_parameters"] = map[string]any{"message_id": b.ReplyTarget, "allow_sending_without_reply": true}
	}
	if m.Album != "" {
		if !canPublishPreparedAlbum(b.Items) {
			return distribution.Outcome{Status: "blocked", Code: "transform_media_unavailable"}
		}
		media := make([]map[string]any, 0, len(b.Items))
		for _, item := range b.Items {
			d := item.Desired
			entry := externalCaption(d, true)
			entry["type"], entry["media"] = d.Kind, d.Media.File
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
	reviewed := b.Rule.RequiresReview()
	for key, value := range externalCaption(m.Desired, reviewed) {
		args[key] = value
	}
	method := "copyMessage"
	if reviewed {
		method = deliveryMediaMethod(m.Desired.Kind)
		if method == "" || !preparedFileID(m.Desired.Media.File) {
			return distribution.Outcome{Status: "blocked", Code: "review_media_unavailable"}
		}
		args[m.Desired.Kind] = m.Desired.Media.File
	} else {
		args["from_chat_id"], args["message_id"] = b.Rule.SourceChat, m.SourceID
	}
	var res receipt
	if err := r.api.CallMethodOnce(ctx, r.token, method, args, &res); err != nil {
		return distError(err, true, m.Attempts)
	}
	return distribution.Outcome{Status: "sent", IDs: []int64{res.ID}}
}
