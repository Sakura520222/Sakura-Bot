// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func TestMySQLOriginalGuardGroupAdoption(t *testing.T) {
	raw := isolatedMySQLWikiStore(t).DB
	manager := &db.Manager{DB: raw}
	ctx := tenant.WithContext(t.Context(), tenant.DefaultSelfHostedContext("guard-import-fixture", "en-US"))
	if err := manager.InitMainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	repo := tenantstore.NewRepository(manager.PlatformDB())
	const (
		supergroup int64 = -1001579090001
		basic      int64 = -157909001
		foreign    int64 = -1001579090003
		noRights   int64 = -1001579090004
		disabled   int64 = -1001579090005
	)
	tid, cid, err := repo.CreateTenant(ctx, "guard-import-fixture", "Shared tenant fixture", "en-US", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	outside := tenant.WithContext(ctx, tenant.Context{TenantID: tid.ID, CommunityID: cid.ID, ActorID: "fixture"})
	if _, err := repo.BindManagedChat(outside, cid.ID, foreign, tenant.ChatTypeSupergroup, "Owned elsewhere", ""); err != nil {
		t.Fatal(err)
	}
	configJSON := fmt.Sprintf(`{"sakura_guard":{"groups":{"%d":{"enabled":true},"%d":{"enabled":true},"%d":{"enabled":true},"%d":{"enabled":true},"%d":{"enabled":false}}}}`,
		supergroup, basic, foreign, noRights, disabled)
	groups, err := enabledOriginalGuardGroups([]byte(configJSON))
	if err != nil || len(groups) != 4 {
		t.Fatalf("enabled Guard scope: %v %v", groups, err)
	}
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ChatID int64 `json:"chat_id"`
			UserID int64 `json:"user_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.ChatID == disabled || req.ChatID == foreign {
			t.Errorf("out of scope chat %d reached Telegram", req.ChatID)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/bot99:test/getChatMember":
			switch {
			case req.UserID == 99:
				fmt.Fprintf(w, `{"ok":true,"result":{"status":"administrator","user":{"id":99,"is_bot":true,"first_name":"Guard"},"can_manage_chat":true,"can_delete_messages":%t,"can_restrict_members":true,"can_invite_users":true}}`, req.ChatID != noRights)
			case req.UserID == 42 && req.ChatID == basic:
				fmt.Fprint(w, `{"ok":true,"result":{"status":"member","user":{"id":42,"first_name":"Member"}}}`)
			case req.UserID == 42 || req.UserID == 43:
				fmt.Fprintf(w, `{"ok":true,"result":{"status":"creator","user":{"id":%d,"first_name":"Owner"}}}`, req.UserID)
			default:
				t.Error("an unconfigured actor reached Telegram")
				w.WriteHeader(http.StatusForbidden)
			}
		case "/bot99:test/getChat":
			kind := "supergroup"
			if req.ChatID == basic {
				kind = "group"
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"id":%d,"type":%q,"title":"Guard group"}}`, req.ChatID, kind)
		default:
			t.Error("unexpected Telegram mutation")
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer probe.Close()
	verify := directBotBindVerifier{api: tg.NewDirectBotAPI(tg.WithDirectBaseURL(probe.URL)), token: "99:test", botID: 99}
	plan := func() (OriginalGuardGroupAdoption, []tenantstore.VerifiedOriginalGuardGroup) {
		t.Helper()
		report, candidates, err := planOriginalGuardGroups(ctx, repo, verify, 99, []int64{42, 43}, groups)
		if err != nil {
			t.Fatal(err)
		}
		return report, candidates
	}
	checked, first := plan()
	if checked.Verified != 2 || checked.Conflicts != 1 || checked.Unavailable != 1 || len(first) != 2 {
		t.Fatalf("unverified groups entered the migration: %+v", checked)
	}
	if _, err := repo.ResolveChatOwner(ctx, supergroup); !errors.Is(err, tenantstore.ErrNotFound) {
		t.Fatalf("check mode wrote a group binding: %v", err)
	}
	if _, err := repo.BindOriginalGuardGroups(outside, first); !errors.Is(err, tenant.ErrCrossTenantAccess) {
		t.Fatalf("a different tenant could adopt old groups: %v", err)
	}
	if _, err := repo.BindManagedChat(ctx, tenant.DefaultCommunityID, basic, tenant.ChatTypeGroup, "Concurrent binding", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.BindOriginalGuardGroups(ctx, first); !errors.Is(err, tenantstore.ErrChatAlreadyBound) {
		t.Fatalf("expected a conflicting binding, got %v", err)
	}
	if _, err := repo.ResolveChatOwner(ctx, supergroup); !errors.Is(err, tenantstore.ErrNotFound) {
		t.Fatalf("a conflicting migration was only partly rolled back: %v", err)
	}
	replanned, pending := plan()
	if replanned.Plan != checked.Plan || replanned.AlreadyBound != 1 || len(pending) != 1 {
		t.Fatalf("idempotent plan changed its scope: %+v", replanned)
	}
	ids, err := repo.BindOriginalGuardGroups(ctx, pending)
	if err != nil || len(ids) != 1 {
		t.Fatalf("binding verified scope: %v %v", ids, err)
	}
	group, err := repo.GetManagedChat(ctx, ids[0])
	if err != nil || group.TelegramChatID != supergroup || group.ChatType != tenant.ChatTypeSupergroup ||
		group.CommunityID != tenant.DefaultCommunityID {
		t.Fatalf("wrong managed group: %+v %v", group, err)
	}
	applied, remaining := plan()
	if applied.Plan != checked.Plan || applied.AlreadyBound != 2 || len(remaining) != 0 {
		t.Fatalf("applying the same plan would write again: %+v", applied)
	}
}
