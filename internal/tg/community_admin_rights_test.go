package tg

import (
	"slices"
	"testing"

	"github.com/go-telegram/bot/models"
)

func TestCommunityChatAdminRightsMatchDiagnostics(t *testing.T) {
	channel := CommunityChatAdminRights(true)
	if !channel.CanPostMessages || !channel.CanEditMessages || !channel.CanDeleteMessages ||
		channel.CanPromoteMembers || channel.CanRestrictMembers {
		t.Fatalf("unexpected channel rights: %+v", channel)
	}
	group := CommunityChatAdminRights(false)
	if !group.CanDeleteMessages || !group.CanRestrictMembers || !group.CanInviteUsers ||
		group.CanPostMessages || group.CanPromoteMembers {
		t.Fatalf("unexpected group rights: %+v", group)
	}
	bot := &models.ChatMember{Type: models.ChatMemberTypeAdministrator, Administrator: &models.ChatMemberAdministrator{CanManageChat: true}}
	if missing := MissingCommunityChatRights(bot, true); !slices.Equal(missing, []string{"post_messages", "edit_messages", "delete_messages"}) {
		t.Fatalf("read-only channel status: %v", missing)
	}
	if missing := MissingCommunityChatRights(bot, false); !slices.Equal(missing, []string{"delete_messages", "restrict_members", "invite_users"}) {
		t.Fatalf("read-only group status: %v", missing)
	}
}
