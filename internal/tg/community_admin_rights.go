// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package tg

import "github.com/go-telegram/bot/models"

type chatAdminRight struct {
	name    string
	channel bool
	group   bool
	request func(*models.ChatAdministratorRights)
	granted func(*models.ChatMemberAdministrator) bool
}

var communityAdminRights = []chatAdminRight{
	{"manage_chat", true, true, func(r *models.ChatAdministratorRights) { r.CanManageChat = true }, func(r *models.ChatMemberAdministrator) bool { return r.CanManageChat }},
	{"post_messages", true, false, func(r *models.ChatAdministratorRights) { r.CanPostMessages = true }, func(r *models.ChatMemberAdministrator) bool { return r.CanPostMessages }},
	{"edit_messages", true, false, func(r *models.ChatAdministratorRights) { r.CanEditMessages = true }, func(r *models.ChatMemberAdministrator) bool { return r.CanEditMessages }},
	{"delete_messages", true, true, func(r *models.ChatAdministratorRights) { r.CanDeleteMessages = true }, func(r *models.ChatMemberAdministrator) bool { return r.CanDeleteMessages }},
	{"restrict_members", false, true, func(r *models.ChatAdministratorRights) { r.CanRestrictMembers = true }, func(r *models.ChatMemberAdministrator) bool { return r.CanRestrictMembers }},
	{"invite_users", false, true, func(r *models.ChatAdministratorRights) { r.CanInviteUsers = true }, func(r *models.ChatMemberAdministrator) bool { return r.CanInviteUsers }},
}

func (r chatAdminRight) required(channel bool) bool {
	return (channel && r.channel) || (!channel && r.group)
}

// CommunityChatAdminRights requests the permissions used to publish and manage channel messages
// or to moderate groups and handle join requests.
func CommunityChatAdminRights(channel bool) *models.ChatAdministratorRights {
	request := new(models.ChatAdministratorRights)
	for _, right := range communityAdminRights {
		if right.required(channel) {
			right.request(request)
		}
	}
	return request
}

// MissingCommunityChatRights returns the Telegram deep-link names of missing rights.
// A nil or non-administrator member is missing every required right.
func MissingCommunityChatRights(member *models.ChatMember, channel bool) []string {
	missing := []string{}
	if member != nil && member.Type == models.ChatMemberTypeOwner {
		return missing
	}
	var admin *models.ChatMemberAdministrator
	if member != nil && member.Type == models.ChatMemberTypeAdministrator {
		admin = member.Administrator
	}
	for _, right := range communityAdminRights {
		if right.required(channel) && (admin == nil || !right.granted(admin)) {
			missing = append(missing, right.name)
		}
	}
	return missing
}
