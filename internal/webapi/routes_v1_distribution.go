// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
)

const distributionPath = "/api/v1/communities/{community_id}/forwarding"
const distributionRulesPath = distributionPath + "/rules"
const distributionReviewsPath = distributionPath + "/reviews"
const distributionReviewDecision = "POST " + distributionReviewsPath + "/{review_id}/decision"

func (s *Server) registerDistribution(mux *http.ServeMux) {
	const p = distributionRulesPath
	for _, pattern := range []string{"GET " + p, "POST " + p, "POST " + p + "/preview", "PUT " + p + "/{rule_id}", "DELETE " + p + "/{rule_id}", "GET " + p + "/{rule_id}/deliveries", "POST " + p + "/{rule_id}/deliveries/{mapping_id}/retry", "POST " + p + "/{rule_id}/reconcile"} {
		mux.HandleFunc(pattern, s.handleDistribution)
	}
	mux.HandleFunc("GET "+distributionReviewsPath, s.handleDistribution)
	mux.HandleFunc("GET "+distributionPath+"/models", s.handleForwardingModels)
	mux.HandleFunc(distributionReviewDecision, s.handleDistribution)
}
func (s *Server) distributionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, distribution.ErrRuleFilters):
		writeV1Error(w, 400, "INVALID_DISTRIBUTION_FILTERS", "请检查筛选与正文处理设置", nil)
	case errors.Is(err, distribution.ErrSmartConsent):
		writeV1Error(w, 409, "SMART_AUTHORIZATION", "请核对所选模型、当前价格和改写授权", nil)
	case errors.Is(err, distribution.ErrRule):
		writeV1Error(w, 400, "INVALID_DISTRIBUTION_RULE", "规则参数无效", nil)
	case errors.Is(err, distribution.ErrCycle):
		writeV1Error(w, 409, "DISTRIBUTION_CYCLE", "此规则会形成循环转发", nil)
	case errors.Is(err, distribution.ErrConflict):
		writeV1Error(w, 409, "DISTRIBUTION_CONFLICT", "路由重复、版本已变更或投递不可安全重试", nil)
	case errors.Is(err, distribution.ErrMissing), errors.Is(err, tenantstore.ErrNotFound):
		writeV1Error(w, 404, "DISTRIBUTION_NOT_FOUND", "频道或规则不存在", nil)
	case errors.Is(err, billing.ErrEntitlementExceeded), errors.Is(err, billing.ErrSubscriptionReadOnly):
		writeV1Error(w, 409, "DISTRIBUTION_QUOTA", "当前套餐的规则数量已达上限", nil)
	case errors.Is(err, botingress.ErrProtectedChannel):
		writeV1Error(w, 409, "DISTRIBUTION_PROTECTED", "来源频道已开启内容保护", nil)
	case errors.Is(err, botingress.ErrDistributionRights):
		writeV1Error(w, 409, "DISTRIBUTION_RIGHTS", "请检查主 Bot 的频道管理和发布权限", nil)
	case errors.Is(err, botingress.ErrNativeCollectorRights):
		writeV1Error(w, 409, "DISTRIBUTION_NATIVE_RIGHTS", "请将所选 UserBot 添加为目标频道管理员并授予发布权限", nil)
	default:
		writeV1Error(w, 503, "DISTRIBUTION_UNAVAILABLE", "频道分发暂时不可用", nil)
	}
}
func (s *Server) handleDistribution(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tc, err := tenant.RequireContext(r.Context())
	if err != nil {
		writeV1Error(w, 401, "UNAUTHORIZED", "需要有效会话", nil)
		return
	}
	c, id := r.PathValue("community_id"), r.PathValue("rule_id")
	perm := rbac.PermContentOperate
	if r.Method == http.MethodDelete {
		perm = rbac.PermRuleDelete
	}
	if rbac.Authorize(s.rbacSubject(r), perm, rbac.Resource{TenantID: tc.TenantID, CommunityID: c}) != nil {
		writeV1Error(w, 403, "FORBIDDEN", "缺少此社区的内容管理权限", nil)
		return
	}
	svc := s.deps.Distribution
	if svc == nil || s.tenantRepo == nil {
		writeV1Error(w, 503, "DISTRIBUTION_UNAVAILABLE", "请启用托管控制面", nil)
		return
	}
	if r.Pattern == "POST "+distributionRulesPath+"/preview" {
		s.previewDistributionFilters(w, r, c)
		return
	}
	if r.Pattern == "GET "+distributionReviewsPath || r.Pattern == distributionReviewDecision {
		s.handleDeliveryReview(w, r, c)
		return
	}
	var data any
	code := 200
	externalReady := s.deps.HostedUserBots != nil && s.deps.ResolveDistributionSource != nil && s.deps.CheckDistributionTarget != nil
	edgeReady := s.deps.EdgeRelay != nil && s.deps.ResolveDistributionSource != nil && s.deps.CheckDistributionTarget != nil
	user, _ := UserFromContext(r.Context())
	originalAllowed := tc.TenantID == tenant.DefaultTenantID && c == tenant.DefaultCommunityID && s.canAccessLegacyAdminAPI(user, tc)
	originalReady := originalAllowed && s.deps.OriginalUserBot != nil && s.deps.OriginalUserBot() &&
		s.deps.ResolveDistributionSource != nil && s.deps.CheckDistributionTarget != nil
	originalNativeReady := originalReady && s.deps.OriginalUserBotTelegramID != nil && s.deps.CheckNativeCollectorTarget != nil
	switch {
	case r.Method == "GET" && id == "":
		var items []distribution.Rule
		items, err = svc.List(r.Context(), c)
		if !tc.HasRole(tenant.RoleTenantOwner) {
			for i := range items {
				items[i].Smart = nil
			}
		}
		result := map[string]any{"items": items, "sender_ready": s.deps.CheckDistribution != nil,
			"external_source_ready": externalReady, "external_edge_ready": edgeReady, "external_media_ready": (externalReady || edgeReady || originalReady) && s.deps.MediaAssets != nil,
			"external_native_ready": externalReady && s.deps.CheckNativeCollectorTarget != nil,
			"original_native_ready": originalNativeReady}
		if originalReady {
			result["original_userbot_id"] = distribution.OriginalUserBotID
		}
		data = result
	case r.Method == "GET":
		var items []distribution.Mapping
		items, err = svc.Mappings(r.Context(), c, id)
		result := map[string]any{"items": items}
		if err == nil && r.URL.Query().Get("usage") == "true" && s.billingSvc != nil && rbac.Authorize(s.rbacSubject(r), rbac.PermBillingManage, rbac.Resource{TenantID: tc.TenantID}) == nil {
			result["usage"], err = s.billingSvc.ForwardingUsage(r.Context(), c, id)
		}
		data = result
	case r.Method == "DELETE":
		var rev int64
		rev, err = strconv.ParseInt(r.URL.Query().Get("revision"), 10, 64)
		if err != nil {
			err = distribution.ErrRule
		} else {
			err = svc.Remove(r.Context(), c, id, rev)
		}
	case r.PathValue("mapping_id") != "":
		err = svc.Retry(r.Context(), c, id, r.PathValue("mapping_id"))
	case r.Method == "POST" && id != "":
		err = svc.ScheduleReconciliation(r.Context(), c, id)
	default:
		var input struct {
			Source   string                     `json:"source_asset"`
			External *externalDistributionInput `json:"external_source"`
			Target   string                     `json:"target_asset"`
			Mode     string                     `json:"mode"`
			Edits    bool                       `json:"sync_edits"`
			Delete   string                     `json:"delete_policy"`
			Enabled  bool                       `json:"enabled"`
			Revision int64                      `json:"revision"`
			Smart    *distribution.SmartPolicy  `json:"smart"`
			Filters  *distribution.RuleFilters  `json:"filters,omitempty"`
			Consent  bool                       `json:"consent"`
		}
		if readJSONStrict(r, &input, 32<<10) != nil {
			err = distribution.ErrRule
			break
		}
		rule := distribution.Rule{ID: id, Source: input.Source, Target: input.Target, Mode: input.Mode, Edits: input.Edits, Delete: input.Delete, Enabled: input.Enabled, Revision: input.Revision}
		rule.Smart, rule.Consent = input.Smart, input.Consent
		rule.Filters = input.Filters
		if input.External != nil {
			original := input.External.UserBot == distribution.OriginalUserBotID
			if rule.Source != "" || (input.External.UserBot == "") == (input.External.Edge == "") ||
				input.External.Edge != "" && rule.Mode == "native" {
				err = distribution.ErrRule
				break
			}
			if original && !originalAllowed {
				err = distribution.ErrMissing
				break
			}
			if id == "" || rule.Enabled {
				if input.External.Edge != "" && !edgeReady {
					writeV1Error(w, 409, "DISTRIBUTION_EDGE_REQUIRED", "请先启用并配对 Edge Relay", nil)
					return
				}
				if original && !originalReady {
					writeV1Error(w, 409, "DISTRIBUTION_ORIGINAL_USERBOT_OFFLINE", "原实例 UserBot 暂未连接", nil)
					return
				}
				if input.External.UserBot != "" && !original && !externalReady {
					writeV1Error(w, 409, "DISTRIBUTION_USERBOT_REQUIRED", "公开来源需要已启用的云端 UserBot", nil)
					return
				}
			}
			if _, targetErr := s.previewForwardingChannel(r.Context(), c, rule.Target); targetErr != nil {
				err = targetErr
				break
			}
			rule.External, err = s.distributionExternalSource(r, c, id, *input.External)
			if err != nil {
				break
			}
		}
		if rule.Mode == "smart" && rule.Enabled {
			if rbac.Authorize(s.rbacSubject(r), rbac.PermBillingManage, rbac.Resource{TenantID: tc.TenantID}) != nil {
				writeV1Error(w, 403, "FORBIDDEN", "启用自动付费改写需要租户所有者授权", nil)
				return
			}
			if !rule.Consent || !s.smartModelReady(rule.Smart) {
				err = distribution.ErrSmartConsent
				break
			}
		}
		if rule.Enabled {
			if rule.External == nil && s.deps.CheckDistribution == nil {
				writeV1Error(w, 409, "MAIN_WEBHOOK_REQUIRED", "请启用主 Bot 的频道分发服务", nil)
				return
			}
			assets := []string{rule.Target}
			if rule.External == nil {
				assets = append(assets, rule.Source)
			}
			var chats []int64
			for _, asset := range assets {
				m, e := s.tenantRepo.GetManagedChat(r.Context(), asset)
				if e != nil {
					err = e
					break
				}
				if !m.Enabled || m.CommunityID != c || m.ChatType != tenant.ChatTypeChannel {
					err = distribution.ErrMissing
					break
				}
				chats = append(chats, m.TelegramChatID)
			}
			if err != nil {
				break
			}
			if rule.External != nil {
				err = s.deps.CheckDistributionTarget(r.Context(), chats[0])
			} else {
				err = s.deps.CheckDistribution(r.Context(), chats[1], chats[0])
			}
			if err != nil {
				break
			}
			if rule.ExternalNative() {
				if s.deps.CheckNativeCollectorTarget == nil {
					writeV1Error(w, 409, "DISTRIBUTION_USERBOT_REQUIRED", "公开频道原生转发需要已连接的 UserBot", nil)
					return
				}
				var user int64
				if rule.External.UserBot == distribution.OriginalUserBotID {
					if originalNativeReady {
						user = s.deps.OriginalUserBotTelegramID()
					}
					if user <= 0 {
						writeV1Error(w, 409, "DISTRIBUTION_ORIGINAL_USERBOT_OFFLINE", "UserBot 未连接", nil)
						return
					}
				} else {
					user, err = svc.CollectorTelegramID(r.Context(), rule.External.UserBot)
					if err != nil {
						break
					}
				}
				if err = s.deps.CheckNativeCollectorTarget(r.Context(), chats[0], user); err != nil {
					break
				}
			}
		}
		saved, saveErr := svc.Save(r.Context(), c, rule)
		if !tc.HasRole(tenant.RoleTenantOwner) {
			saved.Smart = nil
		}
		data, err = saved, saveErr
		if id == "" {
			code = 201
		}
	}
	if err != nil {
		s.distributionError(w, err)
		return
	}
	if r.Method != "GET" {
		s.recordAudit(r, "distribution."+r.Method, id, "community="+c, true, "已更新频道分发任务或规则", 0)
	}
	writeV1OK(w, code, data, "")
}

func (s *Server) handleDeliveryReview(w http.ResponseWriter, r *http.Request, community string) {
	if r.Method == http.MethodGet {
		page, err := s.deps.Distribution.ReviewQueue(r.Context(), community, r.URL.Query().Get("after"))
		if err != nil {
			s.distributionError(w, err)
			return
		}
		writeV1OK(w, http.StatusOK, page, "")
		return
	}
	var input struct {
		Decision string `json:"decision"`
	}
	if readJSONStrict(r, &input, 1024) != nil {
		s.distributionError(w, distribution.ErrRule)
		return
	}
	id := r.PathValue("review_id")
	if err := s.deps.Distribution.DecideReview(r.Context(), community, id, input.Decision); err != nil {
		if errors.Is(err, distribution.ErrConflict) {
			writeV1Error(w, http.StatusConflict, "DISTRIBUTION_REVIEW_CHANGED", "这条投递已处理或内容已更新，请刷新队列", nil)
			return
		}
		s.distributionError(w, err)
		return
	}
	s.recordAudit(r, "distribution.review."+input.Decision, id, "community="+community, true, "已审核频道投递", 0)
	writeV1OK(w, http.StatusOK, nil, "")
}

func (s *Server) previewDistributionFilters(w http.ResponseWriter, r *http.Request, community string) {
	var input struct {
		Mode             string                      `json:"mode"`
		Filters          *distribution.RuleFilters   `json:"filters,omitempty"`
		Samples          []distribution.FilterSample `json:"samples"`
		SourceAsset      string                      `json:"source_asset,omitempty"`
		ExternalUsername string                      `json:"external_username,omitempty"`
		TargetAsset      string                      `json:"target_asset,omitempty"`
	}
	if readJSONStrict(r, &input, 650<<10) != nil {
		s.distributionError(w, distribution.ErrRuleFilters)
		return
	}
	items, err := s.tenantRepo.ListCommunities(r.Context())
	if err != nil {
		s.distributionError(w, err)
		return
	}
	for _, item := range items {
		if item.ID == community {
			rule := distribution.Rule{Mode: input.Mode, Filters: input.Filters}
			if s.deps.Config != nil {
				rule.FooterBotUsername = s.deps.Config.QABotUsername()
			}
			if input.Filters.NeedsSourceMetadata() {
				switch {
				case input.SourceAsset != "" && input.ExternalUsername != "":
					s.distributionError(w, distribution.ErrRuleFilters)
					return
				case input.SourceAsset != "":
					source, err := s.previewForwardingChannel(r.Context(), community, input.SourceAsset)
					if err != nil {
						s.distributionError(w, err)
						return
					}
					rule.SourceChat = source.TelegramChatID
					rule.SourceUsername = source.Username
					rule.SourceTitle = source.Title
				case input.ExternalUsername != "":
					rule.External = &distribution.ExternalSource{Username: input.ExternalUsername}
					if s.deps.ResolveDistributionSource != nil {
						if source, err := s.deps.ResolveDistributionSource(r.Context(), distribution.PublicChannelUsername(input.ExternalUsername)); err == nil {
							rule.SourceChat, rule.External = source.ChatID, &source
						}
					}
				}
			}
			if input.Filters.NeedsTargetChannel() && input.TargetAsset != "" {
				target, err := s.previewForwardingChannel(r.Context(), community, input.TargetAsset)
				if err != nil {
					s.distributionError(w, err)
					return
				}
				rule.TargetChat = target.TelegramChatID
				rule.TargetUsername, rule.TargetTitle = target.Username, target.Title
			}
			result, err := distribution.PreviewFilters(rule, input.Samples)
			if err != nil {
				s.distributionError(w, err)
				return
			}
			writeV1OK(w, http.StatusOK, result, "")
			return
		}
	}
	s.distributionError(w, distribution.ErrMissing)
}

func (s *Server) previewForwardingChannel(ctx context.Context, community, asset string) (*tenant.ManagedChat, error) {
	chat, err := s.tenantRepo.GetManagedChat(ctx, asset)
	if err != nil {
		return nil, err
	}
	if chat.CommunityID != community || !chat.Enabled || chat.ChatType != tenant.ChatTypeChannel {
		return nil, distribution.ErrMissing
	}
	return chat, nil
}

type externalDistributionInput struct {
	Username string `json:"username"`
	UserBot  string `json:"userbot_id,omitempty"`
	Edge     string `json:"edge_device_id,omitempty"`
}

func (s *Server) distributionExternalSource(r *http.Request, community, ruleID string, input externalDistributionInput) (*distribution.ExternalSource, error) {
	name := distribution.PublicChannelUsername(input.Username)
	if name == "" {
		return nil, distribution.ErrRule
	}
	if ruleID != "" {
		current, err := s.deps.Distribution.Get(r.Context(), community, ruleID)
		if err != nil {
			return nil, err
		}
		if current.External != nil && name == current.External.Username && input.UserBot == current.External.UserBot && input.Edge == current.External.Edge {
			return current.External, nil
		}
	}
	if s.deps.ResolveDistributionSource == nil {
		return nil, distribution.ErrMissing
	}
	if input.Edge != "" {
		if err := s.deps.Distribution.CheckCollectorDevice(r.Context(), input.Edge); err != nil {
			return nil, err
		}
	} else {
		if err := s.deps.Distribution.CheckCollectorAccount(r.Context(), input.UserBot); err != nil {
			return nil, err
		}
	}
	source, err := s.deps.ResolveDistributionSource(r.Context(), name)
	if err != nil {
		return nil, err
	}
	source.UserBot, source.Edge = input.UserBot, input.Edge
	return &source, nil
}
