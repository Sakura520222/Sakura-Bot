// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package guard

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	guarddb "github.com/Sakura520222/Sakura-Bot/internal/db/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/guardstate"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/identity"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type MemberAppealFile struct {
	Index int    `json:"index"`
	Kind  string `json:"kind"`
}

type MemberAppealEvidence struct {
	Text  string             `json:"text"`
	At    string             `json:"at"`
	Files []MemberAppealFile `json:"files,omitempty"`
}

type MemberAppeal struct {
	ID             string                 `json:"id"`
	UserID         string                 `json:"user_id"`
	Status         string                 `json:"status"`
	Revision       int64                  `json:"revision"`
	Evidence       []MemberAppealEvidence `json:"evidence"`
	DecisionReason string                 `json:"decision_reason,omitempty"`
}

type MemberAppealPage struct {
	Items          []MemberAppeal `json:"items"`
	HasMore        bool           `json:"has_more"`
	LinkedTelegram bool           `json:"linked_telegram"`
}

type MemberAppealDecision struct {
	Revision int64  `json:"revision"`
	Action   string `json:"action"`
	Reason   string `json:"reason"`
	Key      string `json:"request_key"`
}

type MemberAppealRequest struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	AppealStatus   string `json:"appeal_status"`
	Error          string `json:"error,omitempty"`
	DecisionReason string `json:"decision_reason,omitempty"`
}

// MemberAppeals reads submitted appeals in the selected group. Telegram file
// identifiers are kept server side and can only be resolved by appeal and index.
func (s *Service) MemberAppeals(ctx context.Context, chatID int64, resolved bool, offset int) (MemberAppealPage, error) {
	const pageSize = 15
	scope := guardstate.FromLegacyContext(ctx)
	page := MemberAppealPage{Items: make([]MemberAppeal, 0, pageSize)}
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return page, err
	}
	err = s.repo.Reader(ctx, func(st *guarddb.Store) error {
		actor, err := memberAppealActor(ctx, st, chatID, tc.ActorID)
		if err != nil {
			return err
		}
		page.LinkedTelegram = actor > 0
		rows, err := st.All(ctx, `SELECT a.id,a.user_id,a.status,a.revision,a.payload FROM moderation_appeals a
JOIN moderation_cases c ON c.id=a.case_id AND c.tenant_id=a.tenant_id AND c.chat_id=a.chat_id
WHERE a.tenant_id=? AND c.community_id=? AND a.chat_id=? AND a.status<>'draft'
AND (a.status NOT IN ('submitted','pending','need_info','executing'))=?
ORDER BY a.updated_at DESC,a.id DESC LIMIT ? OFFSET ?`, scope.Tenant, scope.Community, chatID, resolved, pageSize+1, offset)
		if err != nil {
			return err
		}
		page.HasMore = len(rows) > pageSize
		for _, row := range rows[:min(len(rows), pageSize)] {
			view := MemberAppeal{
				ID: rowStr(row, "id"), UserID: strconv.FormatInt(rowInt64(row, "user_id"), 10),
				Status: rowStr(row, "status"), Revision: rowInt64(row, "revision"),
				Evidence: make([]MemberAppealEvidence, 0),
			}
			for _, entry := range appealEvidence(row) {
				item := MemberAppealEvidence{Text: rowStr(entry, "text"), At: rowStr(entry, "at")}
				for i, f := range appealFiles(entry) {
					if kind := rowStr(f, "type"); validAppealFile(kind) && rowStr(f, "file_id") != "" {
						item.Files = append(item.Files, MemberAppealFile{Index: i, Kind: kind})
					}
				}
				view.Evidence = append(view.Evidence, item)
			}
			page.Items = append(page.Items, view)
		}
		return nil
	})
	return page, err
}

func appealEvidence(row guarddb.Row) []map[string]any {
	entries, _ := rowPayload(row)["evidence"].([]any)
	items := make([]map[string]any, len(entries))
	for i, entry := range entries {
		items[i], _ = entry.(map[string]any)
	}
	return items
}

func appealFiles(entry map[string]any) []map[string]any {
	values, _ := entry["files"].([]any)
	files := make([]map[string]any, len(values))
	for i, f := range values {
		files[i], _ = f.(map[string]any)
	}
	return files
}

func validAppealFile(kind string) bool {
	return kind == "photo" || kind == "document" || kind == "video"
}

func (s *Service) MemberAppealFile(ctx context.Context, chatID int64, appealID string, evidence, index int) (string, error) {
	if _, err := tenant.RequireContext(ctx); err != nil {
		return "", err
	}
	var fileID string
	err := s.repo.Reader(ctx, func(st *guarddb.Store) error {
		row, err := st.Get(ctx, appealID)
		if err != nil {
			return err
		}
		if row == nil || rowInt64(row, "chat_id") != chatID || rowStr(row, "status") == "draft" {
			return nil
		}
		items := appealEvidence(row)
		if evidence < 0 || evidence >= len(items) {
			return nil
		}
		files := appealFiles(items[evidence])
		if index >= 0 && index < len(files) && validAppealFile(rowStr(files[index], "type")) {
			fileID = rowStr(files[index], "file_id")
		}
		return nil
	})
	return fileID, err
}

// memberAppealActor binds the platform actor to a Telegram user and rechecks
// the current group, membership and moderation grant on the worker connection.
func memberAppealActor(ctx context.Context, st *guarddb.Store, chatID int64, actorID string) (int64, error) {
	scope := guardstate.FromLegacyContext(ctx)
	row, err := st.One(ctx, `SELECT m.role AS tenant_role,COALESCE(g.role,'') AS community_role,i.subject
FROM tenant_members m
JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
JOIN platform_users u ON u.id=m.user_id AND u.status='active'
JOIN user_identities i ON i.user_id=u.id AND i.provider=?
JOIN managed_chats b ON b.tenant_id=m.tenant_id AND b.community_id=? AND b.telegram_chat_id=? AND b.enabled=TRUE
LEFT JOIN team_community_grants g ON g.tenant_id=m.tenant_id AND g.community_id=b.community_id AND g.user_id=m.user_id
WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' AND b.chat_type IN (?,?)`,
		identity.ProviderTelegramOIDC, scope.Community, chatID, scope.Tenant, actorID, tenant.ChatTypeGroup, tenant.ChatTypeSupergroup)
	if err != nil || row == nil {
		return 0, err
	}
	role := rowStr(row, "tenant_role")
	subject := rbac.Subject{Authenticated: true, UserID: actorID, TenantID: scope.Tenant, Roles: []string{role}}
	if role == tenant.RoleCommunityMember {
		subject.Roles = append(subject.Roles, rowStr(row, "community_role"))
	}
	resource := rbac.Resource{TenantID: scope.Tenant, CommunityID: scope.Community}
	if rbac.Authorize(subject, rbac.PermGuardModerate, resource) != nil {
		return 0, nil
	}
	actor, _ := strconv.ParseInt(rowStr(row, "subject"), 10, 64)
	return actor, nil
}

func (s *Service) webAppealPermission(ctx context.Context, chatID, actor int64, unban bool) (bool, error) {
	if s.ops == nil || !s.permitsChat(ctx, chatID) {
		return false, nil
	}
	p, err := s.ops.Permissions(ctx, chatID, actor)
	if err != nil || p == nil {
		return false, err
	}
	return p.IsCreator || (p.IsAdmin && (!unban || p.CanBanUsers)), nil
}

// QueueMemberAppealReview uses the same review queue and permission checks as
// the Telegram controls. The existing worker owns the actual unban operation.
func (s *Service) QueueMemberAppealReview(ctx context.Context, chatID int64, appealID string, decision MemberAppealDecision) (string, error) {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return "", err
	}
	decision.Reason = strings.TrimSpace(decision.Reason)
	if !guardHexID.MatchString(appealID) || !guardHexID.MatchString(decision.Key) || decision.Revision <= 0 ||
		!slices.Contains([]string{"approve", "reject", "more"}, decision.Action) {
		return "", GuardError("guard.invalid_callback")
	}
	if decision.Reason == "" || utf8.RuneCountInString(decision.Reason) > 1000 {
		return "", GuardError("appeal.reason_required")
	}
	var userID, actor int64
	if err := s.repo.Reader(ctx, func(st *guarddb.Store) error {
		row, err := st.Get(ctx, appealID)
		if err != nil {
			return err
		}
		if row == nil || rowInt64(row, "chat_id") != chatID || rowStr(row, "status") == "draft" {
			return GuardError("guard.invalid_callback")
		}
		userID = rowInt64(row, "user_id")
		actor, err = memberAppealActor(ctx, st, chatID, tc.ActorID)
		return err
	}); err != nil {
		return "", err
	}
	if actor <= 0 {
		return "", GuardError("appeal.telegram_link_required")
	}
	allowed, err := s.webAppealPermission(ctx, chatID, actor, decision.Action == "approve")
	if err != nil {
		return "", err
	}
	if actor == userID || !allowed || !s.Authorized(ctx, actor, chatID) {
		return "", GuardError("error.permission_denied")
	}
	requestID := guarddb.QuickReviewRequestID(appealID, actor, decision.Revision, 0, 0, decision.Action, tc.ActorID+"/"+decision.Key)
	err = s.repo.WithLock(ctx, userID, func(st *guarddb.Store) error {
		row, err := st.Get(ctx, appealID)
		if err != nil {
			return err
		}
		if row == nil || rowInt64(row, "chat_id") != chatID || rowInt64(row, "user_id") != userID {
			return GuardError("guard.invalid_callback")
		}
		existing, err := st.One(ctx, "SELECT id FROM moderation_appeal_requests WHERE appeal_id=? AND id=? AND actor_id=?",
			appealID, requestID, actor)
		if err != nil || existing != nil {
			return err
		}
		if rowInt64(row, "revision") != decision.Revision || !slices.Contains([]string{"submitted", "pending", "need_info"}, rowStr(row, "status")) {
			return GuardError("appeal.stale")
		}
		return st.QueueWebAppealRequest(ctx, appealID, actor, decision.Action, decision.Revision, decision.Reason, requestID, tc.ActorID)
	})
	return requestID, err
}

func (s *Service) MemberAppealReviewStatus(ctx context.Context, chatID int64, appealID, requestID string) (*MemberAppealRequest, error) {
	var result *MemberAppealRequest
	scope := guardstate.FromLegacyContext(ctx)
	err := s.repo.Reader(ctx, func(st *guarddb.Store) error {
		row, err := st.One(ctx, `SELECT r.id,r.status,COALESCE(r.error,a.error,'') AS error,a.status AS appeal_status FROM moderation_appeal_requests r
JOIN moderation_appeals a ON a.id=r.appeal_id
JOIN moderation_cases c ON c.id=a.case_id AND c.tenant_id=a.tenant_id AND c.chat_id=a.chat_id
WHERE a.tenant_id=? AND c.community_id=? AND a.chat_id=? AND a.id=? AND r.id=?`,
			scope.Tenant, scope.Community, chatID, appealID, requestID)
		if err != nil {
			return err
		}
		if row != nil {
			result = &MemberAppealRequest{ID: requestID, Status: rowStr(row, "status"),
				AppealStatus: rowStr(row, "appeal_status"), Error: rowStr(row, "error")}
		}
		return nil
	})
	return result, err
}
