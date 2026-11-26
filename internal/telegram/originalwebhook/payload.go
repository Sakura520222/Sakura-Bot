// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package originalwebhook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
)

const protectedPayload = "sakura-envelope-v1\n"

var errPayloadUnavailable = errors.New("original main Bot update payload is unavailable")

func (q *Queue) payloadScope(p Pin, id int64) crypto.AADScope {
	return crypto.AADScope{
		TenantID:     p.Tenant,
		ResourceType: "original_main_update",
		ResourceID:   fmt.Sprintf("%d/%d/%d/%s/%s", q.bot, id, p.Chat, p.Community, p.Asset),
	}
}

func (q *Queue) protectPayload(p Pin, id int64, event mtproto.WebhookEvent) ([]byte, error) {
	if q.keys == nil {
		return nil, errPayloadUnavailable
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}
	sealed, err := q.keys.Encrypt(raw, q.payloadScope(p, id))
	if err != nil {
		return nil, errPayloadUnavailable
	}
	encoded, err := json.Marshal(sealed)
	if err != nil {
		return nil, err
	}
	return append([]byte(protectedPayload), encoded...), nil
}

func (q *Queue) openPayload(p Pin, id int64, raw []byte) (mtproto.WebhookEvent, error) {
	var event mtproto.WebhookEvent
	if body, protected := bytes.CutPrefix(raw, []byte(protectedPayload)); protected {
		if q.keys == nil {
			return event, errPayloadUnavailable
		}
		var sealed crypto.Envelope
		if err := json.Unmarshal(body, &sealed); err != nil {
			return event, errPayloadUnavailable
		}
		plain, err := q.keys.Decrypt(&sealed, q.payloadScope(p, id))
		if err != nil {
			return event, errPayloadUnavailable
		}
		raw = plain
	}
	// A replacement worker can finish JSON rows left by an earlier receiver.
	if err := json.Unmarshal(raw, &event); err != nil || event.ChatID != p.Chat || event.Kind == "" {
		return mtproto.WebhookEvent{}, errPayloadUnavailable
	}
	return event, nil
}
