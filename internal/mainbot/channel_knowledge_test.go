package mainbot

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
)

func TestChannelKnowledgeRoutesByBoundTenant(t *testing.T) {
	chat := tenant.ManagedChat{ID: "asset", TenantID: "tenant", CommunityID: "community", ChatType: tenant.ChatTypeChannel, Enabled: true}
	msg := &mtproto.IncomingMessage{ChatID: -1002222333444, ChannelPTS: 15, ID: 7, Date: time.Unix(1770000000, 0), Text: "archived"}
	var resolvedErr error
	var mutations []knowledgearchive.Mutation
	events := channelKnowledgeEvents{
		resolve: func(ctx context.Context, id int64) (*tenant.ManagedChat, error) {
			if id != msg.ChatID {
				t.Errorf("wrong Telegram chat: %d", id)
			}
			return &chat, resolvedErr
		},
		apply: func(ctx context.Context, target tenant.ManagedChat, pts int64, changes []knowledgearchive.Mutation) error {
			tc, ok := tenant.FromContext(ctx)
			if !ok || tc.TenantID != chat.TenantID || tc.CommunityID != chat.CommunityID || target.ID != chat.ID || pts != 15 {
				t.Error("archive received an incorrect scope or version")
			}
			mutations = append(mutations, changes...)
			return nil
		},
		logger: slog.Default(),
	}
	ctx := t.Context()
	if events.message(ctx, msg, false, false) || len(mutations) != 0 {
		t.Fatal("UserBot can bypass tenant isolation or write private content")
	}
	if events.message(ctx, msg, true, false) || len(mutations) != 1 || mutations[0].Text != "archived" {
		t.Fatal("managed channel did not reach its private archive")
	}
	ev := mtproto.DeletedMessagesEvent{ChatID: msg.ChatID, ChannelID: 2222333444, ChannelPTS: 15, MessageIDs: []int{7}}
	if events.deleted(ctx, ev, true) || len(mutations) != 2 || !mutations[1].Deleted {
		t.Fatal("main Bot deletion was not captured")
	}
	chat.TenantID = tenant.DefaultTenantID
	if !events.message(ctx, msg, false, false) {
		t.Fatal("default tenant legacy behavior changed")
	}
	resolvedErr = tenantstore.ErrNotFound
	if !events.message(ctx, msg, false, false) {
		t.Fatal("self-hosted unbound channels must still work")
	}
	events.saas = true
	if events.message(ctx, msg, false, false) {
		t.Fatal("hosted unbound event reached default tenant")
	}
	resolvedErr = errors.New("database unavailable")
	if events.message(ctx, msg, true, false) {
		t.Fatal("routing error did not fail closed")
	}
}
