// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package userbotpool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/logging"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/distribution"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/gotd/td/tgerr"
	"golang.org/x/sync/errgroup"
)

type Dialog struct {
	Guard  func(context.Context) error
	ShowQR func(context.Context, []byte, time.Time) error
	SRP    func(context.Context, SRPParameters) (Proof, error)
	Accept func(context.Context, []byte) error
}
type Access struct {
	Session        []byte
	Expected       int64
	Guard          func(context.Context) error
	online         func(context.Context, bool)
	persistSession func(context.Context, []byte) error
}
type Transport interface {
	Login(context.Context, int64, Dialog) error
	Read(context.Context, Access, tenant.ManagedChat, Peer, Job) (Page, []byte, error)
	Logout(context.Context, Access) error
}

type deletedMemberScanTransport interface {
	ScanDeletedMembers(context.Context, Access, tenant.ManagedChat, int) (CleanupScanPage, []byte, error)
}

type deletedMemberRemovalTransport interface {
	RemoveDeletedMember(context.Context, Access, tenant.ManagedChat, int64, int64) (RemovalOutcome, []byte, error)
}

var errDeletedMemberWorkDeferred = errors.New("deleted member work deferred")

func (s *Store) clockSQL() string {
	if s.dialect == database.DialectMySQL {
		return "CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)"
	}
	return "CAST((julianday('now')-2440587.5)*86400000 AS INTEGER)"
}
func (s *Store) eligible(online, scanDeletedMembers, removeDeletedMembers bool) string {
	jobs := `EXISTS(SELECT 1 FROM userbot_history_jobs j WHERE j.tenant_id=a.tenant_id AND j.account_id=a.id AND j.state='queued')`
	if s.distribution != nil {
		jobs += s.forwardingDue()
		jobs += s.forwardingMediaDue()
		jobs += distribution.NativeWorkerDue(s.senderBotID, s.clockSQL())
		if online {
			jobs += liveSourcesDue
		}
	}
	if scanDeletedMembers {
		jobs += s.deletedMemberScanDue()
	}
	if removeDeletedMembers {
		jobs += s.deletedMemberRemovalDue()
	}
	return tenantActive + " AND " + ownerEligible + ` AND (a.state='authorizing' AND a.deadline_ms>` + s.clockSQL() +
		` OR a.state='revoking' OR (a.state='ready' AND ( ` + jobs + ` )))`
}

func (s *Store) take(ctx context.Context, online, scanDeletedMembers, removeDeletedMembers bool) (lease, bool, error) {
	var l lease
	// Platform worker discovers only eligible account IDs and scopes all subsequent use to that account, tenant, generation and random fence.
	eligible := s.eligible(online, scanDeletedMembers, removeDeletedMembers)
	q := `SELECT a.id,a.tenant_id,a.owner_id,a.telegram_user_id,a.generation,a.state,a.deadline_ms FROM tenant_userbots a WHERE a.next_ms<=` + s.clockSQL() + " AND a.lease_until<=" + s.clockSQL() + " AND " + eligible + " ORDER BY a.next_ms,a.consented_ms,a.id LIMIT 1"
	e := s.db.Raw().QueryRowContext(ctx, q).Scan(&l.id, &l.tid, &l.owner, &l.tgID, &l.generation, &l.kind, &l.deadline)
	if errors.Is(e, sql.ErrNoRows) {
		return l, false, nil
	}
	if e != nil {
		return l, false, e
	}
	l.key = database.NewUUIDv7Hex()
	q = fmt.Sprintf(`UPDATE tenant_userbots AS a SET fence=?, lease_until=%s+45000, prompt_box=NULL,proof_box=NULL,prompt_kind='',prompt_nonce='',prompt_until=0
		WHERE a.tenant_id=? AND a.id=? AND a.generation=? AND a.state=? AND a.next_ms<=%s AND a.lease_until<=%s AND %s`,
		s.clockSQL(), s.clockSQL(), s.clockSQL(), eligible)
	res, e := s.db.Raw().ExecContext(ctx, q, l.key, l.tid, l.id, l.generation, l.kind)
	if e != nil {
		return l, false, e
	}
	n, e := res.RowsAffected()
	return l, n == 1, e
}
func (s *Store) fenceWhere() string {
	return `a.id=? AND a.generation=? AND a.fence=? AND a.state=? AND a.lease_until>` + s.clockSQL() + " AND " + tenantActive + " AND " + ownerEligible
}
func (l lease) args() []any { return []any{l.tid, l.id, l.generation, l.key, l.kind} }
func (s *Store) guard(ctx context.Context, l lease, job string) error {
	q := "SELECT a.id FROM tenant_userbots a WHERE a.tenant_id=? AND " + s.fenceWhere()
	args := l.args()
	if l.kind == "authorizing" {
		q += " AND a.deadline_ms>" + s.clockSQL()
	}
	if job != "" {
		q += ` AND EXISTS (SELECT 1 FROM userbot_history_jobs j JOIN managed_chats c ON c.tenant_id=j.tenant_id AND c.community_id=j.community_id AND c.id=j.managed_chat_id
			JOIN private_knowledge_archives ar ON ar.tenant_id=c.tenant_id AND ar.community_id=c.community_id AND ar.managed_chat_id=c.id
			WHERE j.tenant_id=a.tenant_id AND j.account_id=a.id AND j.id=? AND j.state='queued' AND ar.enabled=TRUE AND c.enabled=TRUE AND c.chat_type='channel')`
		args = append(args, job)
	}
	var id string
	e := s.db.Raw().QueryRowContext(ctx, q, args...).Scan(&id)
	if errors.Is(e, sql.ErrNoRows) {
		return ErrLease
	}
	return e
}
func (s *Store) update(ctx context.Context, l lease, stmt string, args ...any) error {
	args = append(args, l.args()...)
	res, e := s.db.Raw().ExecContext(ctx, fmt.Sprintf("UPDATE tenant_userbots AS a SET %s WHERE a.tenant_id=? AND %s", stmt, s.fenceWhere()), args...)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return e
	}
	if n == 0 {
		return ErrLease
	}
	return nil
}
func (s *Store) readSession(ctx context.Context, l lease) ([]byte, error) {
	var box sql.NullString
	e := s.db.Raw().QueryRowContext(ctx, "SELECT a.session_box FROM tenant_userbots a WHERE a.tenant_id=? AND "+s.fenceWhere(), l.args()...).Scan(&box)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, ErrLease
	}
	if e != nil {
		return nil, e
	}
	if !box.Valid {
		return nil, ErrReauth
	}
	return s.openBox(l, "session", box.String)
}
func (s *Store) publish(ctx context.Context, l lease, p Prompt) error {
	p.Until = min(p.Until, l.deadline)
	raw, e := json.Marshal(p)
	if e != nil {
		return e
	}
	box, e := s.seal(l, "prompt-"+l.key, raw)
	if e != nil {
		return e
	}
	return s.update(ctx, l, `prompt_box=?,prompt_nonce=?,prompt_kind=?,prompt_until=?,proof_box=NULL`, box, p.Nonce, p.Kind, p.Until)
}
func (s *Store) awaitProof(ctx context.Context, l lease, p SRPParameters) (Proof, error) {
	n := database.NewUUIDv7Hex()
	if e := s.publish(ctx, l, Prompt{Kind: "srp", Nonce: n, Until: l.deadline, SRP: &p}); e != nil {
		return Proof{}, e
	}
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return Proof{}, ctx.Err()
		case <-t.C:
		}
		var box sql.NullString
		e := s.db.Raw().QueryRowContext(ctx, "SELECT a.proof_box FROM tenant_userbots a WHERE a.tenant_id=? AND "+s.fenceWhere()+" AND a.prompt_nonce=? AND a.deadline_ms>"+s.clockSQL(), append(l.args(), n)...).Scan(&box)
		if errors.Is(e, sql.ErrNoRows) {
			return Proof{}, ErrLease
		}
		if e != nil {
			return Proof{}, e
		}
		if !box.Valid {
			continue
		}
		raw, e := s.openBox(l, "proof-"+l.key, box.String)
		if e != nil {
			return Proof{}, e
		}
		var proof Proof
		if json.Unmarshal(raw, &proof) != nil || proof.Nonce != n {
			return Proof{}, ErrInput
		}
		if e := s.update(ctx, l, "prompt_box=NULL,proof_box=NULL,prompt_kind='',prompt_nonce='',prompt_until=0"); e != nil {
			return Proof{}, e
		}
		return proof, nil
	}
}
func (s *Store) cleanup(ctx context.Context) error {
	clock := s.clockSQL()
	//nolint:tenantsql // Global deadline/revocation sweeper derives ownership with tenantActive and ownerEligible; no tenant payload is selected.
	_, e := s.db.Raw().ExecContext(ctx, `UPDATE tenant_userbots AS a SET last_error=CASE WHEN a.state='revoking' THEN 'check_devices' ELSE 'authorization_expired' END,state='disabled',session_box=NULL,prompt_box=NULL,proof_box=NULL,prompt_kind='',prompt_nonce='',prompt_until=0,fence='',lease_until=0
		WHERE `+tenantActive+` AND a.state IN ('authorizing','ready','revoking') AND ((a.state IN ('authorizing','revoking') AND a.deadline_ms<=`+clock+") OR NOT ("+ownerEligible+"))")
	if e != nil {
		return e
	}
	_, e = s.db.Raw().ExecContext(ctx, `DELETE FROM userbot_peer_cache WHERE EXISTS(SELECT 1 FROM tenant_userbots a WHERE a.tenant_id=userbot_peer_cache.tenant_id AND a.id=userbot_peer_cache.account_id AND a.state='disabled')`)
	if e != nil {
		return e
	}
	_, e = s.db.Raw().ExecContext(ctx, `DELETE FROM userbot_external_peer_cache WHERE EXISTS(SELECT 1 FROM tenant_userbots a WHERE a.tenant_id=userbot_external_peer_cache.tenant_id AND a.id=userbot_external_peer_cache.account_id AND a.state='disabled')`)
	if e != nil {
		return e
	}
	_, e = s.db.Raw().ExecContext(ctx, `UPDATE userbot_history_jobs SET state='cancelled',invite_box=NULL WHERE state='queued' AND NOT EXISTS(
		SELECT 1 FROM tenant_userbots a JOIN managed_chats c ON c.tenant_id=a.tenant_id JOIN private_knowledge_archives ar ON ar.tenant_id=c.tenant_id AND ar.community_id=c.community_id AND ar.managed_chat_id=c.id
		WHERE a.tenant_id=userbot_history_jobs.tenant_id AND a.id=userbot_history_jobs.account_id AND a.generation=userbot_history_jobs.generation AND a.state='ready' AND c.enabled=TRUE AND c.id=userbot_history_jobs.managed_chat_id AND ar.enabled=TRUE)`)
	return e
}

func (s *Store) failure(ctx context.Context, l lease, job string, reason error) error {
	if errors.Is(reason, context.Canceled) || errors.Is(reason, ErrLease) {
		return nil
	}
	if flood, ok := tgerr.AsFloodWait(reason); ok && l.kind == "authorizing" {
		return s.update(ctx, l, "state='disabled',session_box=NULL,prompt_box=NULL,proof_box=NULL,prompt_nonce='',prompt_kind='',prompt_until=0,last_error='flood_wait',next_ms="+s.clockSQL()+"+?", max(flood, time.Second).Milliseconds())
	}
	if errors.Is(reason, ErrReauth) || errors.Is(reason, ErrMismatch) || l.kind == "authorizing" {
		code := "login_failed"
		if errors.Is(reason, ErrReauth) {
			code = "reauth_required"
		} else if errors.Is(reason, ErrMismatch) {
			code = "identity_mismatch"
		}
		return s.update(ctx, l, "state='disabled',session_box=NULL,prompt_box=NULL,proof_box=NULL,prompt_nonce='',prompt_kind='',prompt_until=0,last_error=?", code)
	}
	delay := 10 * time.Second
	code := "telegram_unavailable"
	flood, flooded := tgerr.AsFloodWait(reason)
	if flooded {
		delay = max(flood, time.Second)
		code = "flood_wait"
	}
	terminal := errors.Is(reason, ErrProtected) || errors.Is(reason, knowledgearchive.ErrArchiveChatUnavailable)
	if terminal {
		code = "channel_access_denied"
	}
	if e := s.update(ctx, l, "next_ms="+s.clockSQL()+"+?,last_error=?", delay.Milliseconds(), code); e != nil {
		return e
	}
	if job == "" {
		return nil
	}
	_, e := s.db.Raw().ExecContext(ctx, `UPDATE userbot_history_jobs SET invite_box=CASE WHEN ? OR (attempts>=4 AND NOT ?) THEN NULL ELSE invite_box END,state=CASE WHEN ? OR (attempts>=4 AND NOT ?) THEN 'failed' ELSE state END, attempts=attempts+1,last_error=? WHERE tenant_id=? AND id=? AND account_id=? AND state='queued'
		AND EXISTS(SELECT 1 FROM tenant_userbots a WHERE a.tenant_id=userbot_history_jobs.tenant_id AND a.id=userbot_history_jobs.account_id AND a.fence=? AND a.generation=userbot_history_jobs.generation)`, terminal, flooded, terminal, flooded, code, l.tid, job, l.id, l.key)
	return e
}
func (s *Store) work(ctx context.Context, l lease, api Transport) error {
	if l.kind == "authorizing" {
		now, err := s.now(ctx)
		if err != nil {
			return err
		}
		authCtx, cancel := context.WithTimeout(ctx, time.Duration(max(int64(0), l.deadline-now))*time.Millisecond)
		defer cancel()
		e := api.Login(authCtx, l.tgID, Dialog{
			Guard: func(c context.Context) error { return s.guard(c, l, "") },
			ShowQR: func(c context.Context, qr []byte, expires time.Time) error {
				return s.publish(c, l, Prompt{Kind: "qr", QR: qr, Until: expires.UnixMilli()})
			},
			SRP: func(c context.Context, p SRPParameters) (Proof, error) { return s.awaitProof(c, l, p) },
			Accept: func(c context.Context, data []byte) error {
				if len(data) == 0 {
					return ErrReauth
				}
				box, e := s.seal(l, "session", data)
				if e != nil {
					return e
				}
				return s.update(c, l, "state='ready',session_box=?,prompt_box=NULL,proof_box=NULL,prompt_kind='',prompt_nonce='',prompt_until=0,deadline_ms=0,next_ms=0,last_error=''", box)
			},
		})
		if e != nil {
			return s.failure(ctx, l, "", e)
		}
		return nil
	}
	session, e := s.readSession(ctx, l)
	if e != nil {
		return s.failure(ctx, l, "", e)
	}
	acc := Access{Session: session, Expected: l.tgID, Guard: func(c context.Context) error { return s.guard(c, l, "") }}
	if l.kind == "revoking" {
		if e := api.Logout(ctx, acc); e != nil && !errors.Is(e, ErrReauth) {
			return s.failure(ctx, l, "", e)
		}
		return s.update(ctx, l, "state='disabled',session_box=NULL,last_error='',deadline_ms=0")
	}
	acc.online = func(c context.Context, online bool) { s.recordConnection(c, l, online) }
	acc.persistSession = func(c context.Context, data []byte) error {
		box, err := s.seal(l, "session", data)
		if err != nil {
			return err
		}
		return s.update(c, l, "session_box=?", box)
	}
	if live, ok := api.(liveForwardingTransport); ok && s.distribution != nil {
		if handled, err := s.workLiveForwarding(ctx, l, acc, live); handled || err != nil {
			return err
		}
	}
	_, _, e = s.readyWork(ctx, l, acc, api, 0)
	return e
}

// A live account alternates reconciliation, delivery, media, archive and roster work.
// Single-operation sessions retain their original ordering.
func (s *Store) readyWork(ctx context.Context, l lease, acc Access, api Transport, start int) (int, bool, error) {
	scanner, scanDeletedMembers := api.(deletedMemberScanTransport)
	remover, removeDeletedMembers := api.(deletedMemberRemovalTransport)
	kinds := 4
	if scanDeletedMembers {
		kinds = 5
	}
	if removeDeletedMembers {
		kinds = 6
	}
	for i := range kinds {
		kind := (start + i) % kinds
		var handled bool
		var err error
		if kind == 3 {
			handled, err = s.readHistoryWork(ctx, l, acc, api)
		} else if kind == 4 && scanDeletedMembers {
			handled, err = s.scanDeletedMembersWork(ctx, l, acc, scanner)
		} else if kind == 5 {
			handled, err = s.removeDeletedMemberWork(ctx, l, acc, remover)
		} else if s.distribution != nil {
			switch kind {
			case 0:
				if collector, ok := api.(forwardingTransport); ok {
					handled, err = s.collectForwarding(ctx, l, acc, collector)
				}
			case 1:
				if sender, ok := api.(nativeForwardingTransport); ok {
					handled, err = s.publishNativeForward(ctx, l, acc, sender)
				}
			case 2:
				if collector, ok := api.(forwardingMediaTransport); ok {
					handled, err = s.collectForwardingMedia(ctx, l, acc, collector)
				}
			}
		}
		if handled || err != nil {
			return (kind + 1) % kinds, handled, err
		}
	}
	return start, false, nil
}

func (s *Store) scanDeletedMembersWork(ctx context.Context, l lease, acc Access, scanner deletedMemberScanTransport) (bool, error) {
	work, ok, err := s.nextDeletedMemberScan(ctx, l)
	if err != nil || !ok {
		return false, err
	}
	if err = s.bill.CheckResourceEntitlement(l.ctx(ctx), "userbots", 1); err != nil {
		if errors.Is(err, billing.ErrEntitlementExceeded) || errors.Is(err, billing.ErrSubscriptionReadOnly) {
			return true, s.retryDeletedMemberScan(ctx, l, work, err)
		}
		return true, err
	}
	acc.Guard = func(c context.Context) error { return s.guardDeletedMemberScan(c, l, work.job.ID) }
	scanCtx := tenant.WithContext(ctx, tenant.Context{
		TenantID: l.tid, CommunityID: work.chat.CommunityID, ActorID: l.owner,
	})
	if err = acc.Guard(scanCtx); err != nil {
		return true, err
	}
	page, next, err := scanner.ScanDeletedMembers(scanCtx, acc, work.chat, work.offset)
	if err == nil {
		err = s.storeDeletedMemberPage(ctx, l, work, page, next)
		if !errors.Is(err, ErrInput) && !errors.Is(err, ErrReauth) {
			return true, err
		}
	}
	if ctx.Err() != nil || errors.Is(err, ErrLease) {
		return true, err
	}
	if errors.Is(err, ErrReauth) || errors.Is(err, ErrMismatch) {
		return true, s.failure(ctx, l, "", err)
	}
	if saveErr := s.retryDeletedMemberScan(ctx, l, work, err); saveErr != nil {
		return true, saveErr
	}
	if _, flooded := tgerr.AsFloodWait(err); flooded {
		// Release the account after recording the backoff, even when its
		// scanner is running within a long-lived forwarding connection.
		if err = s.failure(ctx, l, "", err); err != nil {
			return true, err
		}
		return true, errDeletedMemberWorkDeferred
	}
	return true, nil
}

func (s *Store) removeDeletedMemberWork(ctx context.Context, l lease, acc Access, remover deletedMemberRemovalTransport) (bool, error) {
	work, ok, err := s.nextDeletedMemberRemoval(ctx, l)
	if err != nil || !ok {
		return false, err
	}
	acc.Guard = func(c context.Context) error {
		return s.guardDeletedMemberRemoval(c, l, work.scanID, work.userID)
	}
	callCtx := tenant.WithContext(ctx, tenant.Context{
		TenantID: l.tid, CommunityID: work.chat.CommunityID, ActorID: l.owner,
	})
	outcome, next := RemovalReview, []byte(nil)
	if err = acc.Guard(callCtx); err == nil {
		outcome, next, err = remover.RemoveDeletedMember(callCtx, acc, work.chat, work.userID, work.userHash)
	}
	if ctx.Err() != nil || errors.Is(err, ErrLease) {
		return true, err
	}
	// The claim precedes the RPC. After an error the remote result is
	// potentially unknown, so persist review and keep the claim non-replayable.
	if err != nil {
		outcome, next = RemovalReview, nil
	}
	if saveErr := s.storeDeletedMemberRemovalOutcome(ctx, l, work, outcome, next); saveErr != nil {
		return true, saveErr
	}
	if _, flooded := tgerr.AsFloodWait(err); flooded || errors.Is(err, ErrReauth) || errors.Is(err, ErrMismatch) {
		if err = s.failure(ctx, l, "", err); err != nil {
			return true, err
		}
		return true, errDeletedMemberWorkDeferred
	}
	return true, nil
}

func (s *Store) readHistoryWork(ctx context.Context, l lease, acc Access, api Transport) (bool, error) {
	j, chat, peer, e := s.nextJob(ctx, l)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if e := s.bill.CheckResourceEntitlement(l.ctx(ctx), "userbots", 1); e != nil {
		if !errors.Is(e, billing.ErrEntitlementExceeded) && !errors.Is(e, billing.ErrSubscriptionReadOnly) {
			return true, e
		}
		_, err := s.db.Raw().ExecContext(ctx, `UPDATE userbot_history_jobs SET state='failed',invite_box=NULL,last_error='plan_limit' WHERE tenant_id=? AND id=? AND account_id=? AND state='queued' AND EXISTS(SELECT 1 FROM tenant_userbots a WHERE a.tenant_id=userbot_history_jobs.tenant_id AND a.id=userbot_history_jobs.account_id AND a.fence=?)`, l.tid, j.ID, l.id, l.key)
		return true, err
	}
	acc.Guard = func(c context.Context) error { return s.guard(c, l, j.ID) }
	if e = acc.Guard(ctx); e != nil {
		return true, e
	}
	page, next, e := api.Read(ctx, acc, chat, peer, j)
	if e == nil {
		e = s.finishPage(ctx, l, j, chat, page, next)
	}
	if e != nil {
		return true, s.failure(ctx, l, j.ID, e)
	}
	return true, nil
}
func (s *Store) Step(ctx context.Context, api Transport) (bool, error) {
	return s.step(ctx, api, nil)
}

func (s *Store) step(ctx context.Context, api Transport, logger *slog.Logger) (worked bool, err error) {
	defer func() {
		if logger != nil && err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "UserBot 工作暂缓", "error_type", fmt.Sprintf("%T", err))
		}
	}()
	_, online := api.(liveForwardingTransport)
	_, scanDeletedMembers := api.(deletedMemberScanTransport)
	_, removeDeletedMembers := api.(deletedMemberRemovalTransport)
	l, ok, e := s.take(ctx, online, scanDeletedMembers, removeDeletedMembers)
	if e != nil || !ok {
		return ok, e
	}
	ctx = logging.WithOperation(ctx, logging.QueueTraceID("hosted-userbot-lease", l.key), l.id)
	ctx = logging.WithSubject(ctx, l.tid, "", l.owner)
	child, cancel := context.WithCancel(ctx)
	end := make(chan struct{})
	go func() {
		defer close(end)
		timer := time.NewTicker(leaseTTL / 4)
		defer timer.Stop()
		for {
			select {
			case <-child.Done():
				return
			case <-timer.C:
				if e := s.update(child, l, "lease_until="+s.clockSQL()+"+45000"); e != nil {
					cancel()
					return
				}
			}
		}
	}()
	e = s.work(child, l, api)
	cancel()
	<-end
	release, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer done()
	_, releaseErr := s.db.Raw().ExecContext(release, `UPDATE tenant_userbots SET fence='',lease_until=0,prompt_box=NULL,proof_box=NULL,prompt_kind='',prompt_nonce='',prompt_until=0 WHERE tenant_id=? AND id=? AND fence=? AND generation=?`, l.tid, l.id, l.key, l.generation)
	if errors.Is(e, ErrLease) || errors.Is(e, errDeletedMemberWorkDeferred) {
		e = nil
	}
	return true, errors.Join(e, releaseErr)
}
func (s *Store) Run(ctx context.Context, api Transport, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	g, work := errgroup.WithContext(ctx)
	_, scanDeletedMembers := api.(deletedMemberScanTransport)
	_, removeDeletedMembers := api.(deletedMemberRemovalTransport)
	g.Go(func() error {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			if e := s.cleanup(work); e != nil && work.Err() == nil {
				logger.Warn("UserBot 状态清理暂缓")
			}
			if scanDeletedMembers && work.Err() == nil {
				if e := s.cleanupDeletedMemberScans(work); e != nil && work.Err() == nil {
					logger.Warn("UserBot 已销号成员扫描清理暂缓")
				}
			}
			if removeDeletedMembers && work.Err() == nil {
				if e := s.cleanupDeletedMemberRemovals(work); e != nil && work.Err() == nil {
					logger.Warn("UserBot 已销号成员移除状态清理暂缓")
				}
			}
			select {
			case <-work.Done():
				return nil
			case <-t.C:
			}
		}
	})
	for range 2 {
		g.Go(func() error {
			t := time.NewTimer(0)
			defer t.Stop()
			for {
				select {
				case <-work.Done():
					return nil
				case <-t.C:
				}
				d := time.Second
				ok, e := s.step(work, api, logger)
				if e != nil && work.Err() == nil {
					d = 3 * time.Second
				} else if ok {
					d = 100 * time.Millisecond
				}
				t.Reset(d)
			}
		})
	}
	return g.Wait()
}
