// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package managedguard

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	ErrAppealState = errors.New("managed appeal changed")
	ErrAppealInput = errors.New("invalid managed appeal input")
	appealID       = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

type AppealAttachment struct {
	Kind string `json:"kind"`
	File string `json:"file_id"`
}

func (a AppealAttachment) Valid() bool {
	if a.File == "" || len(a.File) > 1024 || strings.TrimSpace(a.File) != a.File {
		return false
	}
	switch a.Kind {
	case "photo", "document", "video", "audio", "voice", "animation", "video_note", "sticker":
		return true
	default:
		return false
	}
}

type AppealEvidence struct {
	Text            string             `json:"text"`
	At              string             `json:"at"`
	Files           []AppealAttachment `json:"files,omitempty"`
	SourceMessageID int64              `json:"source_message_id,omitempty"`
	PromptMessageID int64              `json:"prompt_message_id,omitempty"`
}

type Appeal struct {
	ID             string
	Bot            int64
	User           int64
	BanUntil       int64
	Status         string
	Revision       int64
	Prompt         int64
	OpenedAt       int64
	Evidence       []AppealEvidence
	DecisionReason string
	BanChanged     bool
}

const appealFields = "id,bot_id,user_id,ban_until,status,revision,prompt_id,opened_at,evidence_json,decision_reason"

func scanAppeal(row scanner) (Appeal, error) {
	var out Appeal
	var evidence string
	err := row.Scan(&out.ID, &out.Bot, &out.User, &out.BanUntil, &out.Status, &out.Revision, &out.Prompt, &out.OpenedAt, &evidence, &out.DecisionReason)
	if err == nil {
		err = json.Unmarshal([]byte(evidence), &out.Evidence)
	}
	return out, err
}

func appealInScope(ctx context.Context, q reader, c tenant.ManagedChat, id string) (Appeal, error) {
	row, err := q.QueryRowContext(ctx, "SELECT "+appealFields+" FROM managed_guard_appeals WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=?",
		c.TenantID, c.CommunityID, c.ID, id)
	if err != nil {
		return Appeal{}, err
	}
	return scanAppeal(row)
}

func (s *Store) Appeal(ctx context.Context, c tenant.ManagedChat, id string) (Appeal, error) {
	if err := scope(ctx, c); err != nil {
		return Appeal{}, err
	}
	if !appealID.MatchString(id) {
		return Appeal{}, sql.ErrNoRows
	}
	return appealInScope(ctx, s.db, c, id)
}

func (s *Store) LatestAppealDecision(ctx context.Context, c tenant.ManagedChat, bot, user int64) (Appeal, error) {
	if err := scope(ctx, c); err != nil {
		return Appeal{}, err
	}
	return latestAppealDecision(ctx, s.db, c, bot, user)
}

func latestAppealDecision(ctx context.Context, q reader, c tenant.ManagedChat, bot, user int64) (Appeal, error) {
	if bot <= 0 || user <= 0 {
		return Appeal{}, ErrAppealInput
	}
	row, err := q.QueryRowContext(ctx, `SELECT id,ban_until,status,decision_reason,ban_changed FROM managed_guard_appeals
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND bot_id=? AND user_id=? AND status IN ('approved','rejected')
        ORDER BY opened_at DESC,id DESC LIMIT 1`, c.TenantID, c.CommunityID, c.ID, bot, user)
	if err != nil {
		return Appeal{}, err
	}
	a := Appeal{Bot: bot, User: user}
	err = row.Scan(&a.ID, &a.BanUntil, &a.Status, &a.DecisionReason, &a.BanChanged)
	return a, err
}

// OpenAppeal is called after the group's assigned Bot has checked a live ban.
// Each user can resume an open appeal for the same ban and Bot binding.
func (s *Store) OpenAppeal(ctx context.Context, c tenant.ManagedChat, bot, user, banUntil int64) (Appeal, error) {
	if err := scope(ctx, c); err != nil {
		return Appeal{}, err
	}
	if bot <= 0 || user <= 0 || banUntil < 0 {
		return Appeal{}, ErrAppealInput
	}
	var out Appeal
	err := s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lock(ctx, tx, c); err != nil {
			return err
		}
		row, err := tx.QueryRowContext(ctx, "SELECT "+appealFields+" FROM managed_guard_appeals WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND user_id=? AND active_key=1",
			c.TenantID, c.CommunityID, c.ID, user)
		if err != nil {
			return err
		}
		out, err = scanAppeal(row)
		if err == nil && out.Bot == bot && out.BanUntil == banUntil {
			return nil
		}
		now := s.now().UnixMilli()
		if err == nil {
			if err := supersedeAppeal(ctx, tx, c, out, now); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		decision, err := latestAppealDecision(ctx, tx, c, bot, user)
		if err == nil && decision.Status == "rejected" && !decision.BanChanged && decision.BanUntil == banUntil {
			out = decision
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		out = Appeal{ID: database.NewUUIDv7Hex(), Bot: bot, User: user, BanUntil: banUntil, Status: "draft", Revision: 1, OpenedAt: now}
		_, err = tx.ExecContext(ctx, `INSERT INTO managed_guard_appeals
        (tenant_id,community_id,managed_chat_id,id,bot_id,user_id,ban_until,status,revision,active_key,evidence_json,opened_at,updated_at)
        VALUES(?,?,?,?,?,?,?,'draft',1,1,'[]',?,?)`, c.TenantID, c.CommunityID, c.ID, out.ID, bot, user, banUntil, now, now)
		return err
	})
	return out, err
}

func (s *Store) RecordAppealPrompt(ctx context.Context, c tenant.ManagedChat, a Appeal, prompt int64) error {
	if err := scope(ctx, c); err != nil {
		return err
	}
	if prompt <= 0 || a.Bot <= 0 || a.User <= 0 || !appealID.MatchString(a.ID) {
		return ErrAppealInput
	}
	return s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		// Retain the private chat ownership if an appeal advanced before a prompt receipt arrived.
		record := `INSERT INTO managed_guard_appeal_prompts
        (tenant_id,community_id,managed_chat_id,appeal_id,bot_id,user_id,prompt_id)
        SELECT tenant_id,community_id,managed_chat_id,id,bot_id,user_id,? FROM managed_guard_appeals
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=? AND bot_id=? AND user_id=?`
		if s.dialect == database.DialectSQLite {
			record += ` ON CONFLICT(bot_id,user_id,prompt_id) DO NOTHING`
		} else {
			record += ` ON DUPLICATE KEY UPDATE prompt_id=managed_guard_appeal_prompts.prompt_id`
		}
		_, err := tx.ExecContext(ctx, record, prompt, c.TenantID, c.CommunityID, c.ID, a.ID, a.Bot, a.User)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE managed_guard_appeals SET prompt_id=?
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=? AND bot_id=? AND user_id=? AND revision=?
        AND status IN ('draft','need_info') AND active_key=1`, prompt, c.TenantID, c.CommunityID, c.ID, a.ID, a.Bot, a.User, a.Revision)
		return err
	})
}

// SubmitAppeal accepts evidence only in a reply to the applicant's saved
// prompt, on the same Bot and for the same active ban.
func (s *Store) SubmitAppeal(ctx context.Context, c tenant.ManagedChat, id string, bot, user, prompt, banUntil int64, proof AppealEvidence) error {
	if err := scope(ctx, c); err != nil {
		return err
	}
	proof.Text = strings.TrimSpace(proof.Text)
	if bot <= 0 || user <= 0 || prompt <= 0 || len(proof.Text) > 16<<10 || proof.Text == "" && len(proof.Files) == 0 {
		return ErrAppealInput
	}
	for _, file := range proof.Files {
		if !file.Valid() {
			return ErrAppealInput
		}
	}
	return s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lock(ctx, tx, c); err != nil {
			return err
		}
		a, err := appealInScope(ctx, tx, c, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAppealState
		}
		if err != nil {
			return err
		}
		if a.Bot == bot && a.User == user && proof.SourceMessageID > 0 {
			for _, submitted := range a.Evidence {
				if submitted.SourceMessageID == proof.SourceMessageID {
					if a.BanUntil != banUntil || submitted.PromptMessageID != 0 && submitted.PromptMessageID != prompt ||
						submitted.Text != proof.Text || !slices.Equal(submitted.Files, proof.Files) {
						return ErrAppealState
					}
					return nil
				}
			}
		}
		if a.Bot != bot || a.User != user || a.Prompt != prompt || a.BanUntil != banUntil ||
			a.Status != "draft" && a.Status != "need_info" {
			return ErrAppealState
		}
		now := s.now().UTC()
		proof.At = now.Format(time.RFC3339)
		proof.PromptMessageID = prompt
		payload, err := json.Marshal(append(a.Evidence, proof))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE managed_guard_appeals SET status='pending',prompt_id=0,evidence_json=?,revision=revision+1,updated_at=?
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=?`, string(payload), now.UnixMilli(), c.TenantID, c.CommunityID, c.ID, id)
		return err
	})
}

// EndAppealForBanChange supersedes open appeals when their source ban
// changes. Events predating the observed ban are ignored.
func (s *Store) EndAppealForBanChange(ctx context.Context, c tenant.ManagedChat, bot, user, occurred int64) error {
	if err := scope(ctx, c); err != nil {
		return err
	}
	if bot <= 0 || user <= 0 || occurred <= 0 {
		return ErrAppealInput
	}
	return s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.lock(ctx, tx, c); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE managed_guard_appeals SET ban_changed=TRUE
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND user_id=? AND bot_id=? AND status='rejected'
        AND ban_changed=FALSE AND opened_at<?`, c.TenantID, c.CommunityID, c.ID, user, bot, time.Unix(occurred+1, 0).UnixMilli()); err != nil {
			return err
		}
		row, err := tx.QueryRowContext(ctx, "SELECT "+appealFields+" FROM managed_guard_appeals WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND user_id=? AND bot_id=? AND active_key=1",
			c.TenantID, c.CommunityID, c.ID, user, bot)
		if err != nil {
			return err
		}
		a, err := scanAppeal(row)
		if errors.Is(err, sql.ErrNoRows) || err == nil && occurred < a.OpenedAt/1000 {
			return nil
		}
		if err != nil {
			return err
		}
		return supersedeAppeal(ctx, tx, c, a, s.now().UnixMilli())
	})
}

func closeAppeal(ctx context.Context, tx *database.TenantTx, c tenant.ManagedChat, a Appeal, now int64, status string) error {
	_, err := tx.ExecContext(ctx, `UPDATE managed_guard_appeals SET status=?,active_key=NULL,prompt_id=0,revision=revision+1,updated_at=?
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=? AND active_key=1`, status, now, c.TenantID, c.CommunityID, c.ID, a.ID)
	return err
}

func supersedeAppeal(ctx context.Context, tx *database.TenantTx, c tenant.ManagedChat, a Appeal, now int64) error {
	if err := closeAppeal(ctx, tx, c, a, now, "superseded"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE managed_guard_appeal_reviews SET status='failed',result_code='ban_changed',lease_id='',unban_armed=FALSE,updated_at=?
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND appeal_id=? AND status='pending'`,
		now, c.TenantID, c.CommunityID, c.ID, a.ID)
	return err
}

func checkAppealWrite(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n != 1 {
		return ErrAppealState
	}
	return err
}

func (s *Store) ListAppeals(ctx context.Context, c tenant.ManagedChat, resolved bool, offset int) (guard.MemberAppealPage, error) {
	const pageSize = 15
	page := guard.MemberAppealPage{Items: make([]guard.MemberAppeal, 0, pageSize)}
	if err := scope(ctx, c); err != nil {
		return page, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+appealFields+` FROM managed_guard_appeals
        WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND (active_key IS NULL)=?
        AND status<>'draft' AND evidence_json<>'[]' ORDER BY updated_at DESC,id DESC LIMIT ? OFFSET ?`,
		c.TenantID, c.CommunityID, c.ID, resolved, pageSize+1, offset)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(page.Items) == pageSize {
			page.HasMore = true
			break
		}
		a, err := scanAppeal(rows)
		if err != nil {
			return page, err
		}
		item := guard.MemberAppeal{ID: a.ID, UserID: strconv.FormatInt(a.User, 10), Status: a.Status, Revision: a.Revision, DecisionReason: a.DecisionReason,
			Evidence: make([]guard.MemberAppealEvidence, 0, len(a.Evidence))}
		for _, e := range a.Evidence {
			view := guard.MemberAppealEvidence{Text: e.Text, At: e.At}
			for n, file := range e.Files {
				if file.Valid() {
					view.Files = append(view.Files, guard.MemberAppealFile{Index: n, Kind: file.Kind})
				}
			}
			item.Evidence = append(item.Evidence, view)
		}
		page.Items = append(page.Items, item)
	}
	return page, rows.Err()
}
