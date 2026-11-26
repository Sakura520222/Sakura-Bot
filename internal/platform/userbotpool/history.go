// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type Job struct {
	invite    string
	ID        string `json:"id"`
	Account   string `json:"account_id"`
	Asset     string `json:"managed_chat_id"`
	Community string `json:"community_id"`
	State     string `json:"state"`
	Since     int64  `json:"since"`
	Max       int    `json:"max_messages"`
	Seen      int    `json:"seen_count"`
	Saved     int    `json:"saved_count"`
	Error     string `json:"last_error,omitempty"`
	Offset    int    `json:"-"`
}
type Peer struct {
	ID   int64
	Hash int64
}
type Page struct {
	Items        []knowledgearchive.Mutation
	Peer         Peer
	Offset, Seen int
	Done         bool
}

var inviteHashRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func privateInvite(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	u, e := url.Parse(strings.TrimSpace(raw))
	if e != nil || u.Scheme != "https" || u.Host != "t.me" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", ErrInput
	}
	hash, ok := strings.CutPrefix(u.Path, "/+")
	if !ok {
		hash, ok = strings.CutPrefix(u.Path, "/joinchat/")
	}
	if !ok || !inviteHashRE.MatchString(hash) {
		return "", ErrInput
	}
	return hash, nil
}

func (s *Store) StartHistory(ctx context.Context, account, community, asset string, days, maxCount int, consent bool, inviteLink string) (string, error) {
	if !consent || days < 1 || days > 365 || maxCount < 1 || maxCount > 10000 {
		return "", ErrInput
	}
	hint, err := privateInvite(inviteLink)
	if err != nil {
		return "", err
	}
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return "", e
	}
	if e := s.bill.CheckResourceEntitlement(ctx, "userbots", 1); e != nil {
		return "", e
	}
	tx, e := s.db.Raw().BeginTx(ctx, nil)
	if e != nil {
		return "", e
	}
	defer tx.Rollback()
	var gen int64
	e = tx.QueryRowContext(ctx, `SELECT a.generation FROM tenant_userbots a JOIN managed_chats c ON c.tenant_id=a.tenant_id JOIN private_knowledge_archives ar ON ar.tenant_id=c.tenant_id AND ar.community_id=c.community_id AND ar.managed_chat_id=c.id
		WHERE a.id=? AND a.tenant_id=? AND a.owner_id=? AND a.state='ready' AND c.id=? AND c.community_id=? AND c.chat_type='channel' AND c.enabled=TRUE AND ar.enabled=TRUE AND `+tenantActive+" AND "+ownerEligible+s.lock(), account, tc.TenantID, tc.ActorID, asset, community).Scan(&gen)
	if errors.Is(e, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if e != nil {
		return "", e
	}
	var prior string
	e = tx.QueryRowContext(ctx, `SELECT id FROM userbot_history_jobs WHERE tenant_id=? AND account_id=? AND managed_chat_id=? AND state='queued' LIMIT 1`, tc.TenantID, account, asset).Scan(&prior)
	if e == nil {
		return "", ErrConflict
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return "", e
	}
	id := database.NewUUIDv7Hex()
	now := time.Now().UTC()
	var invite any
	if hint != "" {
		sealed, err := s.seal(lease{tid: tc.TenantID, id: account, generation: gen}, "invite-"+id, []byte(hint))
		if err != nil {
			return "", err
		}
		invite = sealed
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO userbot_history_jobs(id,tenant_id,community_id,account_id,managed_chat_id,generation,state,since_sec,max_messages,created_ms,invite_box) VALUES(?,?,?,?,?,?,'queued',?,?,?,?)`, id, tc.TenantID, community, account, asset, gen, now.Add(-time.Duration(days)*24*time.Hour).Unix(), maxCount, now.UnixMilli(), invite)
	if e != nil {
		return "", e
	}
	return id, tx.Commit()
}
func (s *Store) Jobs(ctx context.Context, account string) ([]Job, error) {
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return nil, e
	}
	rows, e := s.db.Raw().QueryContext(ctx, `SELECT j.id,j.account_id,j.managed_chat_id,j.community_id,j.state,j.since_sec,j.max_messages,j.seen_count,j.saved_count,j.last_error FROM userbot_history_jobs j JOIN tenant_userbots a ON a.id=j.account_id AND a.tenant_id=j.tenant_id WHERE j.tenant_id=? AND j.account_id=? AND a.owner_id=? ORDER BY j.id DESC LIMIT 30`, tc.TenantID, account, tc.ActorID)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		var j Job
		if e := rows.Scan(&j.ID, &j.Account, &j.Asset, &j.Community, &j.State, &j.Since, &j.Max, &j.Seen, &j.Saved, &j.Error); e != nil {
			return nil, e
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
func (s *Store) CancelJob(ctx context.Context, account, id string) error {
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return e
	}
	_, e = s.db.Raw().ExecContext(ctx, `UPDATE userbot_history_jobs SET state='cancelled',invite_box=NULL WHERE id=? AND account_id=? AND tenant_id=? AND state='queued' AND EXISTS(SELECT 1 FROM tenant_userbots a WHERE a.id=userbot_history_jobs.account_id AND a.tenant_id=userbot_history_jobs.tenant_id AND a.owner_id=? AND `+tenantActive+" AND "+ownerEligible+")", id, account, tc.TenantID, tc.ActorID)
	return e
}

func (s *Store) nextJob(ctx context.Context, l lease) (Job, tenant.ManagedChat, Peer, error) {
	var j Job
	var chat tenant.ManagedChat
	var box, inv sql.NullString
	e := s.db.Raw().QueryRowContext(ctx, `SELECT j.id,j.community_id,j.managed_chat_id,j.since_sec,j.max_messages,j.seen_count,j.offset_id,c.telegram_chat_id,COALESCE(c.username,''),p.peer_box,j.invite_box
		FROM userbot_history_jobs j JOIN managed_chats c ON c.tenant_id=j.tenant_id AND c.community_id=j.community_id AND c.id=j.managed_chat_id
		JOIN private_knowledge_archives ar ON ar.tenant_id=c.tenant_id AND ar.community_id=c.community_id AND ar.managed_chat_id=c.id
		LEFT JOIN userbot_peer_cache p ON p.tenant_id=j.tenant_id AND p.account_id=j.account_id AND p.managed_chat_id=j.managed_chat_id
		WHERE j.tenant_id=? AND j.account_id=? AND j.generation=? AND j.state='queued' AND c.enabled=TRUE AND c.chat_type='channel' AND ar.enabled=TRUE ORDER BY j.id LIMIT 1`, l.tid, l.id, l.generation).Scan(&j.ID, &j.Community, &j.Asset, &j.Since, &j.Max, &j.Seen, &j.Offset, &chat.TelegramChatID, &chat.Username, &box, &inv)
	if e != nil {
		return j, chat, Peer{}, e
	}
	chat.ID, chat.CommunityID, chat.TenantID, chat.Enabled, chat.ChatType = j.Asset, j.Community, l.tid, true, tenant.ChatTypeChannel
	var peer Peer
	if box.Valid {
		raw, e := s.openBox(l, "peer-"+j.Asset, box.String)
		if e != nil || json.Unmarshal(raw, &peer) != nil {
			return j, chat, Peer{}, ErrReauth
		}
	}
	if inv.Valid {
		data, err := s.openBox(l, "invite-"+j.ID, inv.String)
		if err != nil {
			return j, chat, Peer{}, err
		}
		j.invite = string(data)
	}
	return j, chat, peer, nil
}
func (s *Store) finishPage(ctx context.Context, l lease, j Job, chat tenant.ManagedChat, p Page, session []byte) error {
	kind, rawID := mtproto.ParseMarkedPeerID(chat.TelegramChatID)
	if kind != mtproto.PeerKindChannel || p.Peer.ID != rawID || p.Peer.Hash == 0 || len(session) == 0 {
		return ErrProtected
	}
	if len(p.Items) > p.Seen || p.Seen < 0 || p.Seen > PageSize || p.Seen > j.Max-j.Seen || (!p.Done && (p.Offset <= 0 || j.Offset > 0 && p.Offset >= j.Offset)) {
		return ErrInput
	}
	raw, _ := json.Marshal(p.Peer)
	peer, e := s.seal(l, "peer-"+chat.ID, raw)
	if e != nil {
		return e
	}
	sealed, e := s.seal(l, "session", session)
	if e != nil {
		return e
	}
	ctx = l.ctx(ctx)
	return s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		row, e := tx.QueryRowContext(ctx, `SELECT a.id FROM tenant_userbots a WHERE a.tenant_id=? AND a.id=? AND a.generation=? AND a.fence=? AND a.state='ready' AND a.lease_until>`+s.clockSQL()+" AND "+tenantActive+" AND "+ownerEligible+s.lock(), l.tid, l.id, l.generation, l.key)
		if e != nil {
			return e
		}
		var id string
		if e = row.Scan(&id); errors.Is(e, sql.ErrNoRows) {
			return ErrLease
		} else if e != nil {
			return e
		}
		saved, e := s.archive.ImportHistory(ctx, tx, chat, j.Since, p.Items)
		if e != nil {
			return e
		}
		row, e = tx.QueryRowContext(ctx, `SELECT id FROM userbot_history_jobs WHERE tenant_id=? AND id=? AND state='queued' AND offset_id=? AND account_id=? AND managed_chat_id=?`+s.lock(), l.tid, j.ID, j.Offset, l.id, chat.ID)
		if e != nil {
			return e
		}
		if e = row.Scan(&id); errors.Is(e, sql.ErrNoRows) {
			return ErrLease
		} else if e != nil {
			return e
		}
		if p.Peer.ID != 0 {
			if e = s.storeManagedPeer(ctx, tx, l, chat.ID, peer); e != nil {
				return e
			}
		}
		state := "queued"
		if p.Done || j.Seen+p.Seen >= j.Max {
			state = "completed"
		}
		_, e = tx.ExecContext(ctx, `UPDATE userbot_history_jobs SET state=?,invite_box=NULL,offset_id=?,seen_count=seen_count+?,saved_count=saved_count+?,attempts=0,last_error='' WHERE tenant_id=? AND id=?`, state, p.Offset, p.Seen, saved, l.tid, j.ID)
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, fmt.Sprintf(`UPDATE tenant_userbots SET session_box=?,last_error='',next_ms=%s+3000 WHERE tenant_id=? AND id=? AND fence=?`, s.clockSQL()), sealed, l.tid, l.id, l.key)
		return e
	})
}

func (s *Store) storeManagedPeer(ctx context.Context, tx *database.TenantTx, l lease, asset, peerBox string) error {
	q := `INSERT INTO userbot_peer_cache (tenant_id,account_id,managed_chat_id,peer_box) VALUES(?,?,?,?)`
	if s.dialect == database.DialectMySQL {
		q += " ON DUPLICATE KEY UPDATE peer_box=VALUES(peer_box)"
	} else {
		q += " ON CONFLICT(tenant_id,account_id,managed_chat_id) DO UPDATE SET peer_box=excluded.peer_box"
	}
	_, err := tx.ExecContext(ctx, q, l.tid, l.id, asset, peerBox)
	return err
}

func CancelOnPause(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat) error {
	_, e := tx.ExecContext(ctx, `UPDATE userbot_history_jobs SET state='cancelled',invite_box=NULL WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND state='queued'`, chat.TenantID, chat.CommunityID, chat.ID)
	return e
}

// LocalHistoryJob lets the edge process supply its private invitation locally.
// The normalized hash is used only by the fixed MTProto channel lookup.
func LocalHistoryJob(since int64, limit, offset int, privateLink string) (Job, error) {
	h, e := privateInvite(privateLink)
	if e != nil || since <= 0 || limit < 1 || limit > PageSize || offset < 0 {
		return Job{}, ErrInput
	}
	return Job{Since: since, Max: limit, Offset: offset, invite: h}, nil
}
