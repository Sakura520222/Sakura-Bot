package handlers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/sessions"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

const submissionDraftTTL = 24 * time.Hour

var ErrSubmissionDraftExpired = errors.New("submission draft was already consumed or expired")

// SubmissionDraftRef links a final submission to the exact draft consumed by
// the repository. It is populated from storage, never from Telegram input.
type SubmissionDraftRef struct {
	ID  string
	Key string
}

type SubmissionDrafts struct {
	records *sessions.Store
	keys    *crypto.KeyRing
	botKey  string
}

func NewSubmissionDrafts(records *sessions.Store, keys *crypto.KeyRing, botID int64) *SubmissionDrafts {
	return &SubmissionDrafts{records: records, keys: keys, botKey: "qa:" + strconv.FormatInt(botID, 10)}
}

type savedSubmission struct {
	State     subState             `json:"state"`
	Title     string               `json:"title"`
	Content   *string              `json:"content"`
	Anonymous bool                 `json:"anonymous"`
	Channel   string               `json:"channel"`
	Media     []submissionMediaRef `json:"media"`
}
type submissionMediaRef struct {
	Kind     string `json:"kind"`
	FileID   string `json:"file_id"`
	UniqueID string `json:"unique_id"`
	MIME     string `json:"mime"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
}

// Only the original account's private compatibility dispatcher has this store.
func originalDraftContext(ctx context.Context) (context.Context, error) {
	if scope, ok := tenant.FromContext(ctx); ok && scope.TenantID != tenant.DefaultTenantID {
		return nil, tenant.ErrCrossTenantAccess
	}
	return tenant.WithContext(ctx, tenant.Context{TenantID: tenant.DefaultTenantID, CommunityID: tenant.DefaultCommunityID}), nil
}

func (d *SubmissionDrafts) sealScope(actor int64) crypto.AADScope {
	return crypto.AADScope{TenantID: tenant.DefaultTenantID, ResourceType: sessions.KindSubmissionFSM, ResourceID: fmt.Sprintf("%s:%d", d.botKey, actor)}
}
func (d *SubmissionDrafts) load(ctx context.Context, actor int64) (*subSession, error) {
	r, err := d.records.Get(ctx, sessions.KindSubmissionFSM, actor, d.botKey)
	if errors.Is(err, sessions.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var sealed string
	if err = json.Unmarshal(r.Payload, &sealed); err != nil {
		return nil, err
	}
	raw, err := d.keys.DecryptString(sealed, d.sealScope(actor))
	if err != nil {
		return nil, err
	}
	var draft savedSubmission
	if err = json.Unmarshal([]byte(raw), &draft); err != nil {
		return nil, err
	}
	if draft.State < subWaitingTitle || draft.State > subConfirm {
		return nil, errors.New("invalid submission draft state")
	}
	s := &subSession{state: draft.State, title: draft.Title, content: draft.Content, isAnonymous: draft.Anonymous, targetChannel: draft.Channel,
		ref: &SubmissionDraftRef{ID: r.ID, Key: r.StateKey}}
	for _, f := range draft.Media {
		s.mediaFiles = append(s.mediaFiles, mediaFile{kind: f.Kind, fileID: f.FileID, fileUniqueID: f.UniqueID, mimeType: f.MIME, fileName: f.Name, fileSize: f.Size})
	}
	return s, nil
}
func (d *SubmissionDrafts) save(ctx context.Context, actor int64, s *subSession) error {
	if s == nil {
		return d.records.Delete(ctx, sessions.KindSubmissionFSM, actor, d.botKey)
	}
	draft := savedSubmission{State: s.state, Title: s.title, Content: s.content, Anonymous: s.isAnonymous, Channel: s.targetChannel}
	for _, f := range s.mediaFiles {
		draft.Media = append(draft.Media, submissionMediaRef{Kind: f.kind, FileID: f.fileID, UniqueID: f.fileUniqueID, MIME: f.mimeType, Name: f.fileName, Size: f.fileSize})
	}
	raw, err := json.Marshal(draft)
	if err != nil {
		return err
	}
	sealed, err := d.keys.EncryptString(string(raw), d.sealScope(actor))
	if err != nil {
		return err
	}
	_, err = d.records.Put(ctx, sessions.KindSubmissionFSM, actor, d.botKey, sealed, submissionDraftTTL)
	return err
}

func (d *SubmissionDrafts) active(ctx context.Context, actor int64) bool {
	_, err := d.records.Get(ctx, sessions.KindSubmissionFSM, actor, d.botKey)
	return !errors.Is(err, sessions.ErrNotFound)
}

// RunExpiry reclaims expired sessions even when their users do not return.
func (d *SubmissionDrafts) RunExpiry(ctx context.Context, log *slog.Logger) {
	scope, err := originalDraftContext(ctx)
	if err != nil {
		return
	}
	timer := time.NewTicker(10 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			call, cancel := context.WithTimeout(scope, 3*time.Second)
			_, err = d.records.CleanupExpired(call)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Warn("已到期交互会话稍后清理")
			}
		}
	}
}

type submissionEffectsKey struct{}
type submissionEffects struct {
	send         []func(context.Context)
	storeHandled bool
}

// Flush interactive prompts only after the transition is durable. This also
// keeps a user from receiving two confirmations after a failed commit.
func deferSubmissionEffect(ctx context.Context, send func(context.Context)) bool {
	effects, _ := ctx.Value(submissionEffectsKey{}).(*submissionEffects)
	if effects == nil {
		return false
	}
	effects.send = append(effects.send, send)
	return true
}
func isDurableSubmission(ctx context.Context) bool {
	_, ok := ctx.Value(submissionEffectsKey{}).(*submissionEffects)
	return ok
}

func (h *SubmissionHandler) handleDurable(ctx context.Context, su *subUpdate) bool {
	draftCtx, err := originalDraftContext(ctx)
	if err != nil {
		return false
	}
	prior, err := h.drafts.load(draftCtx, su.userID)
	if err != nil {
		h.log.Warn("无法读取已保存的投稿草稿")
		tg.MarkWebhookDispatchUncertain(ctx)
		return true
	}
	local := h.getSession(su.userID)
	h.setSession(su.userID, prior)
	defer h.setSession(su.userID, local)
	effects := &submissionEffects{}
	handled := h.dispatchUpdate(context.WithValue(draftCtx, submissionEffectsKey{}, effects), su)
	if !handled {
		return false
	}
	if !effects.storeHandled {
		if err = h.drafts.save(draftCtx, su.userID, h.getSession(su.userID)); err != nil {
			h.log.Warn("无法保存投稿草稿")
			tg.MarkWebhookDispatchUncertain(ctx)
			return true
		}
	}
	for _, send := range effects.send {
		send(ctx)
	}
	return true
}

func (h *SubmissionHandler) materializeSubmissionMedia(ctx context.Context, refs []mediaFile) ([]mediaFile, error) {
	files := slices.Clone(refs)
	for i := range files {
		file, err := h.api.GetFile(ctx, files[i].fileID)
		if err != nil {
			return nil, err
		}
		if file == nil || file.FilePath == "" || file.FileSize > maxMediaSize {
			return nil, errors.New("submission attachment is unavailable")
		}
		data, err := h.download(ctx, h.api, file)
		if err != nil {
			return nil, err
		}
		if len(data) == 0 || len(data) > int(maxMediaSize) {
			return nil, errors.New("submission attachment is unavailable")
		}
		files[i].fileData = base64.StdEncoding.EncodeToString(data)
		files[i].fileSize = int64(len(data))
	}
	return files, nil
}
