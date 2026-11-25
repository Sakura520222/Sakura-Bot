// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package integrations

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type Event struct {
	ID        string `json:"id"`
	Topic     string `json:"topic"`
	Community string `json:"community_id"`
	Asset     string `json:"managed_chat_id"`
	MessageID int64  `json:"telegram_message_id,omitempty"`
	Revision  int64  `json:"revision,omitempty"`
	Occurred  int64  `json:"occurred_at"`
}

func (s *Service) ChatBound(ctx context.Context, tx *database.TenantTx, chat *tenant.ManagedChat) error {
	return s.publish(ctx, tx, *chat, "chat.bound", chat.ID, 0, 0)
}
func (s *Service) ArchiveChanged(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, msg, revision int64, deleted bool) error {
	topic := "archive.message"
	if deleted {
		topic = "archive.removed"
	}
	return s.publish(ctx, tx, chat, topic, fmt.Sprintf("%d.%d", revision, msg), msg, revision)
}
func (s *Service) publish(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, topic, key string, msg, revision int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM outgoing_webhooks WHERE tenant_id=? AND community_id=? AND topic=? ORDER BY id`, chat.TenantID, chat.CommunityID, topic)
	if err != nil {
		return err
	}
	var hooks []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		hooks = append(hooks, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(hooks) == 0 {
		return nil
	}
	gate := `INSERT INTO webhook_dispatch_gates(tenant_id) VALUES(?)`
	if s.dialect == database.DialectMySQL {
		gate += " ON DUPLICATE KEY UPDATE tenant_id=tenant_id"
	} else {
		gate += " ON CONFLICT DO NOTHING"
	}
	if _, err := tx.ExecContext(ctx, gate, chat.TenantID); err != nil {
		return err
	}
	now := s.now().Unix()
	for _, hook := range hooks {
		id := database.NewUUIDv7Hex()
		body, err := json.Marshal(Event{ID: id, Topic: topic, Community: chat.CommunityID, Asset: chat.ID, MessageID: msg, Revision: revision, Occurred: now})
		if err != nil {
			return err
		}
		q := `INSERT INTO webhook_deliveries(id,tenant_id,community_id,hook_id,asset_id,source_key,topic,payload,state,attempts,next_at,lease,response_code,created_at,updated_at)
   VALUES(?,?,?,?,?,?,?,?,'pending',0,?,'',0,?,?)`
		if s.dialect == database.DialectMySQL {
			q += " ON DUPLICATE KEY UPDATE id=id"
		} else {
			q += " ON CONFLICT DO NOTHING"
		}
		if _, err := tx.ExecContext(ctx, q, id, chat.TenantID, chat.CommunityID, hook, chat.ID, key, topic, string(body), now, now, now); err != nil {
			return err
		}
	}
	return nil
}

type attempt struct {
	id, tenant, community, hook, lease string
	count                              int
	created                            int64
	body                               []byte
}

func (s *Service) claim(ctx context.Context) (*attempt, error) {
	tx, err := s.db.Raw().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := s.now()
	// One bounded in-flight delivery per tenant. Least recently served tenants
	// go first, and a stalled destination occupies only its own delivery gate.
	q := `SELECT g.tenant_id FROM webhook_dispatch_gates g WHERE g.available_at<=?
		AND EXISTS(SELECT 1 FROM tenants t WHERE t.id=g.tenant_id AND t.status='active')
		AND EXISTS(SELECT 1 FROM webhook_deliveries d WHERE d.tenant_id=g.tenant_id AND d.state IN ('pending','sending') AND d.next_at<=?)
		ORDER BY g.last_sent,g.tenant_id LIMIT 1`
	if s.dialect == database.DialectMySQL {
		q += " FOR UPDATE SKIP LOCKED"
	}
	var a attempt
	err = tx.QueryRowContext(ctx, q, now.UnixMilli(), now.Unix()).Scan(&a.tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(ctx, `SELECT id,community_id,hook_id,attempts,created_at,payload FROM webhook_deliveries WHERE tenant_id=? AND state IN ('pending','sending')
	AND next_at<=? ORDER BY next_at,seq LIMIT 1`+s.lock(), a.tenant, now.Unix()).Scan(&a.id, &a.community, &a.hook, &a.count, &a.created, &a.body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.count++
	a.lease = database.NewUUIDv7Hex()
	_, err = tx.ExecContext(ctx, `UPDATE webhook_deliveries SET state='sending',attempts=?,next_at=?,lease=?,updated_at=? WHERE tenant_id=? AND id=?`, a.count, s.now().Unix()+30, a.lease, s.now().Unix(), a.tenant, a.id)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE webhook_dispatch_gates SET available_at=?,last_sent=?,lease=? WHERE tenant_id=?`, now.Add(30*time.Second).UnixMilli(), now.UnixMilli(), a.lease, a.tenant); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &a, nil
}
func signature(key, timestamp string, body []byte) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(timestamp + "."))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func (s *Service) deliver(ctx context.Context, a attempt) (status int, cancelled bool, err error) {
	if s.ring == nil {
		return 0, false, ErrUnavailable
	}
	row, err := s.db.Scoped().QueryRowContext(ctx, `SELECT h.actor_id,h.sealed_url,h.sealed_secret FROM outgoing_webhooks h
  JOIN webhook_deliveries d ON d.tenant_id=h.tenant_id AND d.hook_id=h.id AND d.community_id=h.community_id
  JOIN managed_chats m ON m.id=d.asset_id AND m.tenant_id=d.tenant_id AND m.community_id=d.community_id
  WHERE d.tenant_id=? AND d.id=? AND d.lease=? AND d.state='sending' AND m.enabled=TRUE`, a.tenant, a.id, a.lease)
	if err != nil {
		return 0, false, err
	}
	var actor, sealedURL, sealedSecret string
	if err = row.Scan(&actor, &sealedURL, &sealedSecret); errors.Is(err, sql.ErrNoRows) {
		return 0, true, nil
	} else if err != nil {
		return 0, false, err
	}
	if err = s.manager(ctx, a.tenant, a.community, actor); errors.Is(err, ErrDenied) {
		return 0, true, nil
	} else if err != nil {
		return 0, false, err
	}
	open := func(kind, encoded string) (string, error) {
		return s.ring.DecryptString(encoded, crypto.AADScope{TenantID: a.tenant, ResourceType: kind, ResourceID: a.hook})
	}
	endpoint, err := open("webhook_url", sealedURL)
	if err != nil {
		return 0, false, err
	}
	key, err := open("webhook_secret", sealedSecret)
	if err != nil {
		return 0, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(a.body))
	if err != nil {
		return 0, true, nil
	}
	ts := strconv.FormatInt(s.now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Sakura-Bot-Webhook/3")
	req.Header.Set("X-Sakura-Event-ID", a.id)
	req.Header.Set("X-Sakura-Timestamp", ts)
	req.Header.Set("X-Sakura-Signature", signature(key, ts, a.body))
	resp, err := s.http.Do(req)
	if err != nil {
		return 0, false, nil
	} // The error can contain the configured URL; record only the status class.
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, false, nil
}

func (s *Service) ProcessOne(ctx context.Context) (bool, error) {
	if s.ring == nil {
		return false, nil
	}
	a, err := s.claim(ctx)
	if err != nil || a == nil {
		return false, err
	}
	tctx := tenant.WithContext(ctx, tenant.Context{TenantID: a.tenant, CommunityID: a.community})
	var status int
	var cancelled bool
	var deliverErr error
	if a.count <= 8 && s.now().Unix()-a.created < 86400 {
		status, cancelled, deliverErr = s.deliver(tctx, *a)
	}
	now := s.now().Unix()
	state := "pending"
	switch {
	case cancelled:
		state = "cancelled"
	case status >= 200 && status < 300:
		state = "delivered"
	case a.count >= 8 || now-a.created >= 86400 || status >= 300 && status < 500 && status != 408 && status != 429:
		state = "failed"
	}
	next := now + int64(15<<min(a.count, 10))
	finish, done := context.WithTimeout(context.WithoutCancel(tctx), 5*time.Second)
	defer done()
	err = s.db.Scoped().WithTenantTx(finish, nil, func(tx *database.TenantTx) error {
		// Same gate-then-delivery lock order as claim.
		if _, err := tx.ExecContext(finish, `UPDATE webhook_dispatch_gates SET available_at=?,lease='' WHERE tenant_id=? AND lease=?`, s.now().Add(250*time.Millisecond).UnixMilli(), a.tenant, a.lease); err != nil {
			return err
		}
		_, err := tx.ExecContext(finish, `UPDATE webhook_deliveries SET state=?,response_code=?,next_at=?,lease='',updated_at=? WHERE tenant_id=? AND id=? AND lease=? AND state='sending'`,
			state, status, next, now, a.tenant, a.id, a.lease)
		return err
	})
	return true, errors.Join(err, deliverErr)
}

func (s *Service) Retry(ctx context.Context, cid, id string) error {
	tc, err := s.scope(ctx, cid)
	if err != nil {
		return err
	}
	res, err := s.db.Scoped().ExecContext(ctx, `UPDATE webhook_deliveries SET state='pending',attempts=0,next_at=?,updated_at=? WHERE tenant_id=? AND community_id=? AND id=? AND state='failed' AND created_at>=?`,
		s.now().Unix(), s.now().Unix(), tc.TenantID, cid, id, s.now().Unix()-86400)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrInvalid
	}
	return nil
}

func (s *Service) Run(ctx context.Context, log *slog.Logger) {
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(cleaner bool) { defer wg.Done(); s.runWorker(ctx, log, cleaner) }(i == 0)
	}
	wg.Wait()
}

func (s *Service) runWorker(ctx context.Context, log *slog.Logger, cleaner bool) {
	var cleanup time.Time
	for ctx.Err() == nil {
		if cleaner && !s.now().Before(cleanup) {
			//nolint:tenantsql // Expire exhausted rate windows across all tenants, in bounded batches.
			_, err := s.db.Raw().ExecContext(ctx, `DELETE FROM api_rate_windows WHERE minute<? LIMIT 2000`, s.now().Unix()/60-2)
			if err != nil && ctx.Err() == nil {
				log.Warn("清理 API 限流窗口失败")
			}
			//nolint:tenantsql // Remove terminal webhook delivery metadata after its retention period.
			_, err = s.db.Raw().ExecContext(ctx, `DELETE FROM webhook_deliveries WHERE state IN ('delivered','failed','cancelled') AND updated_at<? LIMIT 2000`, s.now().Unix()-30*86400)
			if err != nil && ctx.Err() == nil {
				log.Warn("清理 Webhook 投递记录失败")
			}
			cleanup = s.now().Add(time.Minute)
		}
		worked, err := s.ProcessOne(ctx)
		if err != nil && ctx.Err() == nil {
			log.Warn("处理出站 Webhook 失败", "error", err)
		}
		if worked && err == nil {
			continue
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
