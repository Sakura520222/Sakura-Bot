// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package publishing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rolegrants"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	ErrDenied   = errors.New("publication requires channel content permissions")
	ErrMissing  = errors.New("publication or eligible channel not found")
	ErrConflict = errors.New("publication already changed or cannot be modified")
	idPattern   = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

const (
	Scheduled = "scheduled"
	Sending   = "sending"
	Published = "published"
	Cancelled = "cancelled"
	Failed    = "failed"
	Unknown   = "unknown"
)

type Draft struct {
	Asset     string `json:"asset_id"`
	Markdown  string `json:"markdown"`
	PublishAt int64  `json:"publish_at"`
}

type Publication struct {
	Draft
	ID          string `json:"id"`
	CommunityID string `json:"community_id"`
	Revision    int64  `json:"revision"`
	State       string `json:"state"`
	MessageID   int64  `json:"telegram_message_id,omitempty"`
	Code        string `json:"result_code,omitempty"`
	UpdatedAt   int64  `json:"updated_at"`
}

type Page struct {
	Items    []Publication `json:"items"`
	Total    int64         `json:"total"`
	Channels []Channel     `json:"channels"`
}

type Channel struct {
	ID         string `json:"id"`
	TelegramID int64  `json:"telegram_chat_id,string"`
	Username   string `json:"username"`
	Title      string `json:"title"`
}

type Store struct {
	db     *database.PlatformDB
	grants *rolegrants.Store
}

func New(db *database.PlatformDB) *Store {
	return &Store{db: db, grants: rolegrants.New(db)}
}

func (s *Store) authorize(ctx context.Context, tx *database.TenantTx, tc tenant.Context, community string) error {
	if !idPattern.MatchString(community) || !idPattern.MatchString(tc.ActorID) {
		return ErrDenied
	}
	row, err := tx.QueryRowContext(ctx, `SELECT m.role,COALESCE(g.role,'') FROM tenant_members m
		JOIN platform_users u ON u.id=m.user_id AND u.status='active'
		JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
		JOIN communities c ON c.tenant_id=m.tenant_id AND c.id=?
		LEFT JOIN team_community_grants g ON g.tenant_id=m.tenant_id AND g.user_id=m.user_id AND g.community_id=c.id
		WHERE m.tenant_id=? AND m.user_id=? AND m.status='active' FOR SHARE`, community, tc.TenantID, tc.ActorID)
	if err != nil {
		return err
	}
	var role, grant string
	if err = row.Scan(&role, &grant); errors.Is(err, sql.ErrNoRows) {
		return ErrDenied
	} else if err != nil {
		return err
	}
	roles := []string{role}
	if role == tenant.RoleCommunityMember && grant != "" {
		roles = append(roles, grant)
	}
	subject := rbac.Subject{Authenticated: true, UserID: tc.ActorID, TenantID: tc.TenantID, Roles: roles}
	resource := rbac.Resource{TenantID: tc.TenantID, CommunityID: community}
	if rbac.Authorize(subject, rbac.PermContentOperate, resource) == nil {
		return nil
	}
	allowed, err := s.grants.InTenantTx(ctx, tx, community, rolegrants.ContentPublish, true)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrDenied
	}
	return nil
}

func (s *Store) inCommunity(ctx context.Context, community string, fn func(*database.TenantTx, tenant.Context) error) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return ErrDenied
	}
	return s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.authorize(ctx, tx, tc, community); err != nil {
			return err
		}
		return fn(tx, tc)
	})
}

func (s *Store) CanOperate(ctx context.Context, community string) error {
	return s.inCommunity(ctx, community, func(*database.TenantTx, tenant.Context) error { return nil })
}

func publicationTarget(ctx context.Context, tx *database.TenantTx, tid, community, asset string) (int64, error) {
	row, err := tx.QueryRowContext(ctx, `SELECT telegram_chat_id FROM managed_chats
		WHERE tenant_id=? AND community_id=? AND id=? AND chat_type='channel' AND enabled=TRUE FOR SHARE`, tid, community, asset)
	if err != nil {
		return 0, err
	}
	var chat int64
	if err := row.Scan(&chat); errors.Is(err, sql.ErrNoRows) {
		return 0, ErrMissing
	} else if err != nil {
		return 0, err
	}
	return chat, nil
}

func (s *Store) Target(ctx context.Context, community, asset string) (int64, error) {
	var chat int64
	err := s.inCommunity(ctx, community, func(tx *database.TenantTx, tc tenant.Context) error {
		var err error
		chat, err = publicationTarget(ctx, tx, tc.TenantID, community, asset)
		return err
	})
	return chat, err
}

const fields = `id,community_id,managed_chat_id,markdown,publish_at,revision,state,telegram_message_id,result_code,updated_at`

type scanner interface{ Scan(...any) error }

func scanPublication(row scanner) (Publication, error) {
	var job Publication
	err := row.Scan(&job.ID, &job.CommunityID, &job.Asset, &job.Markdown, &job.PublishAt, &job.Revision,
		&job.State, &job.MessageID, &job.Code, &job.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrMissing
	}
	return job, err
}

func getPublication(ctx context.Context, tx *database.TenantTx, tid, community, id string) (Publication, error) {
	row, err := tx.QueryRowContext(ctx, "SELECT "+fields+` FROM scheduled_publications WHERE tenant_id=? AND community_id=? AND id=?`, tid, community, id)
	if err != nil {
		return Publication{}, err
	}
	return scanPublication(row)
}

func (s *Store) List(ctx context.Context, community string, limit, offset int) (Page, error) {
	page := Page{Items: []Publication{}, Channels: []Channel{}}
	if limit < 1 || limit > 100 || offset < 0 {
		return page, ErrInput
	}
	err := s.inCommunity(ctx, community, func(tx *database.TenantTx, tc tenant.Context) error {
		count, err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM scheduled_publications WHERE tenant_id=? AND community_id=?", tc.TenantID, community)
		if err != nil {
			return err
		}
		if err = count.Scan(&page.Total); err != nil {
			return err
		}
		channels, err := tx.QueryContext(ctx, `SELECT id,telegram_chat_id,COALESCE(username,''),COALESCE(title,'')
			FROM managed_chats WHERE tenant_id=? AND community_id=? AND chat_type='channel' AND enabled=TRUE ORDER BY id`,
			tc.TenantID, community)
		if err != nil {
			return err
		}
		for channels.Next() {
			var channel Channel
			if err := channels.Scan(&channel.ID, &channel.TelegramID, &channel.Username, &channel.Title); err != nil {
				channels.Close()
				return err
			}
			page.Channels = append(page.Channels, channel)
		}
		err = channels.Err()
		channels.Close()
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+fields+` FROM scheduled_publications
			WHERE tenant_id=? AND community_id=? ORDER BY publish_at DESC,id DESC LIMIT ? OFFSET ?`, tc.TenantID, community, limit, offset)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			job, err := scanPublication(rows)
			if err != nil {
				return err
			}
			page.Items = append(page.Items, job)
		}
		return rows.Err()
	})
	return page, err
}

func requestPublication(ctx context.Context, tx *database.TenantTx, tid, community, key string) (Publication, error) {
	row, err := tx.QueryRowContext(ctx, "SELECT "+fields+` FROM scheduled_publications
		WHERE tenant_id=? AND community_id=? AND client_key=? FOR UPDATE`, tid, community, key)
	if err != nil {
		return Publication{}, err
	}
	return scanPublication(row)
}

func (s *Store) Save(ctx context.Context, community, id, key string, revision int64, draft Draft) (Publication, error) {
	if !idPattern.MatchString(draft.Asset) || (id == "" && !idPattern.MatchString(key)) ||
		(id != "" && (!idPattern.MatchString(id) || revision < 1)) {
		return Publication{}, ErrInput
	}
	msg, err := Render(draft.Markdown)
	if err != nil {
		return Publication{}, err
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return Publication{}, err
	}
	var saved Publication
	err = s.inCommunity(ctx, community, func(tx *database.TenantTx, tc tenant.Context) error {
		tid := tc.TenantID
		if id == "" {
			old, err := requestPublication(ctx, tx, tid, community, key)
			if err == nil {
				if old.Draft != draft {
					return ErrConflict
				}
				saved = old
				return nil
			}
			if !errors.Is(err, ErrMissing) {
				return err
			}
		}
		now := time.Now().UnixMilli()
		if draft.PublishAt <= now {
			return ErrInput
		}
		if _, err := publicationTarget(ctx, tx, tid, community, draft.Asset); err != nil {
			return err
		}
		if id != "" {
			result, err := tx.ExecContext(ctx, `UPDATE scheduled_publications
				SET managed_chat_id=?,actor_id=?,markdown=?,message_json=?,publish_at=?,next_attempt=?,revision=revision+1,result_code='',updated_at=?
				WHERE tenant_id=? AND community_id=? AND id=? AND revision=? AND state='scheduled'`,
				draft.Asset, tc.ActorID, draft.Markdown, body, draft.PublishAt, draft.PublishAt, now, tid, community, id, revision)
			if err := expectChange(result, err); err != nil {
				return err
			}
			saved, err = getPublication(ctx, tx, tid, community, id)
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO scheduled_publications
			(id,tenant_id,community_id,managed_chat_id,actor_id,client_key,markdown,message_json,publish_at,next_attempt,revision,state,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,1,'scheduled',?) ON DUPLICATE KEY UPDATE id=id`,
			database.NewUUIDv7Hex(), tid, community, draft.Asset, tc.ActorID, key,
			draft.Markdown, body, draft.PublishAt, draft.PublishAt, now)
		if err != nil {
			return err
		}
		saved, err = requestPublication(ctx, tx, tid, community, key)
		if err == nil && saved.Draft != draft {
			return ErrConflict
		}
		return err
	})
	return saved, err
}

func expectChange(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err == nil && affected != 1 {
		return ErrConflict
	}
	return err
}

func (s *Store) Cancel(ctx context.Context, community, id string, revision int64) (Publication, error) {
	if !idPattern.MatchString(id) || revision < 1 {
		return Publication{}, ErrInput
	}
	var job Publication
	err := s.inCommunity(ctx, community, func(tx *database.TenantTx, tc tenant.Context) error {
		result, err := tx.ExecContext(ctx, `UPDATE scheduled_publications
			SET state='cancelled',revision=revision+1,updated_at=?
			WHERE tenant_id=? AND community_id=? AND id=? AND revision=? AND state='scheduled'`,
			time.Now().UnixMilli(), tc.TenantID, community, id, revision)
		if err := expectChange(result, err); err != nil {
			return err
		}
		job, err = getPublication(ctx, tx, tc.TenantID, community, id)
		return err
	})
	return job, err
}
