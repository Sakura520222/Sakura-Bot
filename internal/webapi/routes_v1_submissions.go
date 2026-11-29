// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/db"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
)

type SubmissionPublisher interface {
	ResolveSubmissionTarget(context.Context, string) (int64, error)
	PublishReviewedSubmission(context.Context, db.Submission, int64) error
	NotifyRejectedSubmission(context.Context, db.Submission)
}

const communitySubmissionsPath = "/api/v1/communities/{community_id}/submissions"

func (s *Server) registerCommunitySubmissions(mux *http.ServeMux) {
	mux.HandleFunc("GET "+communitySubmissionsPath, s.handleCommunitySubmissions)
	mux.HandleFunc("GET "+communitySubmissionsPath+"/{submission_id}", s.handleCommunitySubmissions)
	mux.HandleFunc("GET "+communitySubmissionsPath+"/{submission_id}/media/{media_index}", s.handleCommunitySubmissions)
	mux.HandleFunc("POST "+communitySubmissionsPath+"/{submission_id}/review", s.handleCommunitySubmissions)
}

func submissionReviewError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrSubmissionDenied):
		writeV1Error(w, 403, "SUBMISSION_DENIED", "缺少此社区的内容审核权限", nil)
	case errors.Is(err, db.ErrSubmissionMissing):
		writeV1Error(w, 404, "SUBMISSION_MISSING", "投稿或附件不存在", nil)
	case errors.Is(err, db.ErrSubmissionInput):
		writeV1Error(w, 400, "SUBMISSION_INPUT", "审核参数无效", nil)
	case errors.Is(err, db.ErrSubmissionConflict):
		writeV1Error(w, 409, "SUBMISSION_CONFLICT", "投稿已变更，请刷新后继续", nil)
	case errors.Is(err, db.ErrSubmissionTarget), errors.Is(err, botingress.ErrDistributionRights):
		writeV1Error(w, 409, "SUBMISSION_TARGET", "请检查投稿频道是否已接入此社区并授予主 Bot 发布权限", nil)
	default:
		writeV1Error(w, 503, "SUBMISSION_UNAVAILABLE", "投稿审核暂时不可用", nil)
	}
}

func (s *Server) handleCommunitySubmissions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := tenant.RequireContext(r.Context()); err != nil {
		writeV1Error(w, 401, "UNAUTHORIZED", "需要有效会话", nil)
		return
	}
	manager := s.deps.DB
	if manager == nil || s.tenantRepo == nil {
		submissionReviewError(w, errors.New("submission store unavailable"))
		return
	}
	community := r.PathValue("community_id")
	idText := r.PathValue("submission_id")
	if idText == "" {
		offset := 0
		if value := r.URL.Query().Get("offset"); value != "" {
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 {
				submissionReviewError(w, db.ErrSubmissionInput)
				return
			}
			offset = n
		}
		filter := r.URL.Query().Get("status")
		if filter == "" {
			filter = "pending"
		} else if filter == "all" {
			filter = ""
		}
		items, total, err := manager.ListCommunitySubmissions(r.Context(), community, filter, 20, offset)
		if err != nil {
			submissionReviewError(w, err)
			return
		}
		channels, err := s.tenantRepo.ListCommunityChats(r.Context(), community)
		if err != nil {
			submissionReviewError(w, err)
			return
		}
		writeV1OK(w, 200, map[string]any{"items": items, "total": total, "channels": channels,
			"can_publish": s.deps.SubmissionReviews != nil}, "")
		return
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id < 1 {
		submissionReviewError(w, db.ErrSubmissionInput)
		return
	}
	switch r.Pattern {
	case "GET " + communitySubmissionsPath + "/{submission_id}/media/{media_index}":
		s.serveSubmissionMedia(w, r, community, id)
	case "POST " + communitySubmissionsPath + "/{submission_id}/review":
		s.reviewSubmission(w, r, community, id)
	default:
		item, err := manager.ReadCommunitySubmissionView(r.Context(), community, id)
		if err != nil {
			submissionReviewError(w, err)
			return
		}
		writeV1OK(w, 200, item, "")
	}
}

func (s *Server) reviewSubmission(w http.ResponseWriter, r *http.Request, community string, id int64) {
	var input struct {
		Revision int64  `json:"revision"`
		Decision string `json:"decision"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.Revision < 1 {
		submissionReviewError(w, db.ErrSubmissionInput)
		return
	}
	var approve, signature bool
	switch input.Decision {
	case "approve", "approve_with_signature":
		approve, signature = true, input.Decision == "approve_with_signature"
	case "reject":
	default:
		submissionReviewError(w, db.ErrSubmissionInput)
		return
	}
	ctx := r.Context()
	queue := s.deps.DB
	item, err := queue.ReadCommunitySubmissionView(ctx, community, id)
	if err != nil {
		submissionReviewError(w, err)
		return
	}
	if item.Status != "pending" || item.ReviewRevision != input.Revision {
		submissionReviewError(w, db.ErrSubmissionConflict)
		return
	}
	if signature && (!item.IsAnonymous || strings.TrimSpace(item.SubmitterName) == "") {
		submissionReviewError(w, db.ErrSubmissionInput)
		return
	}
	publisher := s.deps.SubmissionReviews
	var target int64
	if approve {
		if publisher == nil {
			submissionReviewError(w, errors.New("submission publisher unavailable"))
			return
		}
		target = item.TargetChatID
		if target == 0 {
			target, err = publisher.ResolveSubmissionTarget(ctx, item.TargetChannel)
		}
		if err == nil && s.deps.CheckDistributionTarget != nil {
			err = s.deps.CheckDistributionTarget(ctx, target)
		}
		if err != nil {
			submissionReviewError(w, err)
			return
		}
	}
	decision, err := queue.ReviewCommunitySubmission(ctx, community, id, input.Revision, target, approve, signature)
	if err != nil {
		submissionReviewError(w, err)
		return
	}
	item.Status, item.ReviewRevision = decision.Status, decision.ReviewRevision
	item.ReviewedAt, item.SignatureForced = decision.ReviewedAt, decision.SignatureForced
	if approve {
		item.TargetChatID = target
	}
	tc, _ := tenant.FromContext(ctx)
	tc.CommunityID = community
	send, cancel := context.WithTimeout(tenant.WithContext(context.WithoutCancel(ctx), tc), 45*time.Second)
	defer cancel()
	if approve {
		// The approved state is durable. A missing delivery receipt is shown as
		// pending confirmation and never authorizes a second publish attempt.
		if queue.ConfirmCommunitySubmissionDelivery(send, community, id, decision.ReviewRevision, target) == nil &&
			publisher.PublishReviewedSubmission(send, decision, target) == nil {
			receipt, done := context.WithTimeout(tenant.WithContext(context.WithoutCancel(ctx), tc), 5*time.Second)
			err := queue.RecordCommunitySubmissionPublished(receipt, community, id, decision.ReviewRevision)
			done()
			if err == nil {
				item.Status = "published"
				item.ReviewRevision++
			}
		}
	} else if publisher != nil {
		publisher.NotifyRejectedSubmission(send, decision)
	}
	writeV1OK(w, 200, item, "")
}

func (s *Server) serveSubmissionMedia(w http.ResponseWriter, r *http.Request, community string, id int64) {
	index, err := strconv.Atoi(r.PathValue("media_index"))
	if err != nil || index < 0 {
		submissionReviewError(w, db.ErrSubmissionInput)
		return
	}
	raw, err := s.deps.DB.ReadCommunitySubmissionMedia(r.Context(), community, id, index)
	if err != nil {
		submissionReviewError(w, err)
		return
	}
	var file struct {
		Data string `json:"file_data"`
		Name string `json:"file_name"`
	}
	const maxMediaBytes = db.SubmissionMediaMaxBytes
	if json.Unmarshal(raw, &file) != nil || len(file.Data) > base64.StdEncoding.EncodedLen(maxMediaBytes) {
		submissionReviewError(w, db.ErrSubmissionMissing)
		return
	}
	data, err := base64.StdEncoding.DecodeString(file.Data)
	if err != nil || len(data) == 0 || len(data) > maxMediaBytes {
		submissionReviewError(w, db.ErrSubmissionMissing)
		return
	}
	name := path.Base(strings.Replace(file.Name, "\\", "/", -1))
	if name == "." || name == "/" || name == "" {
		name = "submission-attachment"
	}
	contentType, disposition := http.DetectContentType(data), "inline"
	switch contentType {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "video/mp4", "audio/mpeg", "audio/ogg":
	default:
		contentType, disposition = "application/octet-stream", "attachment"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": name}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}
