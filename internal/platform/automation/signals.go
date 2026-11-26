package automation

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/wikispaces"
)

func businessKind(kind string) bool {
	return kind == MemberJoined || kind == GuardReport || kind == AIClassified
}

type sqlEventTx struct{ *sql.Tx }

func (t sqlEventTx) QueryRowContext(ctx context.Context, q string, args ...any) (*sql.Row, error) {
	return t.Tx.QueryRowContext(ctx, q, args...), nil
}

// signal is called only by trusted producers in the transaction that observes
// or commits their business fact. Keys are server-derived and never contain text.
func (s *Store) signalFilter() string {
	asset := "JSON_UNQUOTE(JSON_EXTRACT(v.definition,'$.managed_chat_id'))"
	if s.dialect != database.DialectMySQL {
		asset = "json_extract(v.definition,'$.managed_chat_id')"
	}
	return " AND EXISTS(SELECT 1 FROM workflow_versions v WHERE v.tenant_id=workflows.tenant_id AND v.workflow_id=workflows.id AND v.version=workflows.version AND " + asset + "=? AND v.created_at<=?)"
}
func (s *Store) WantsMember(ctx context.Context, chat tenant.ManagedChat, at int64) (bool, error) {
	var n int
	e := s.db.Raw().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflows WHERE tenant_id=? AND community_id=? AND trigger_kind=? AND enabled=TRUE"+s.signalFilter()+")", chat.TenantID, chat.CommunityID, MemberJoined, chat.ID, at*1000+999).Scan(&n)
	return n == 1, e
}
func (s *Store) signal(ctx context.Context, tx eventTx, chat tenant.ManagedChat, kind, id, sample string, occurred ...int64) error {
	tc, e := tenant.RequireContext(ctx)
	if e != nil || tc.TenantID != chat.TenantID || tc.CommunityID != chat.CommunityID || !businessKind(kind) || id == "" || len(sample) > 128 {
		return ErrDenied
	}
	var asset string
	r, e := tx.QueryRowContext(ctx, `SELECT m.id FROM managed_chats m JOIN tenants t ON t.id=m.tenant_id AND t.status='active'
 WHERE m.tenant_id=? AND m.community_id=? AND m.id=? AND m.telegram_chat_id=? AND m.enabled=TRUE`+s.lock(), chat.TenantID, chat.CommunityID, chat.ID, chat.TelegramChatID)
	if e != nil {
		return e
	}
	if e = r.Scan(&asset); errors.Is(e, sql.ErrNoRows) {
		return nil
	} else if e != nil {
		return e
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	r, e = tx.QueryRowContext(ctx, "SELECT source_key FROM workflow_signals WHERE tenant_id=? AND community_id=? AND asset_id=? AND kind=? AND source_key=?", chat.TenantID, chat.CommunityID, chat.ID, kind, key)
	if e != nil {
		return e
	}
	var seen string
	if e = r.Scan(&seen); e == nil {
		return nil
	} else if !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	_, e = tx.ExecContext(ctx, "INSERT INTO workflow_signals(tenant_id,community_id,asset_id,kind,source_key,sample,created_at) VALUES(?,?,?,?,?,?,?)", chat.TenantID, chat.CommunityID, chat.ID, kind, key, sample, s.now().UnixMilli())
	if e != nil {
		return e
	}
	cutoff := s.now().UnixMilli()
	if len(occurred) > 0 {
		cutoff = occurred[0]*1000 + 999
	}
	_, e = s.publish(ctx, tx, chat, source{kind: kind, key: key, cutoff: cutoff}, "")
	return e
}

func (s *Store) Member(ctx context.Context, chat tenant.ManagedChat, user, at int64, invited bool, stream string, delivery int64) error {
	if user <= 0 || at <= 0 || delivery <= 0 {
		return ErrInvalid
	}
	sample := "join"
	if invited {
		sample = "invited"
	}
	return s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		// Telegram service messages, chat_member updates and MTProto can describe
		// the same transition. Count the distinct receipts in each individual
		// stream, then join the first occurrences, the second occurrences, etc.
		bucket := sha256.Sum256([]byte(fmt.Sprintf("%d/%d", user, at)))
		args := []any{chat.TenantID, chat.CommunityID, chat.ID, bucket[:], stream}
		r, e := tx.QueryRowContext(ctx, "SELECT id FROM managed_chats WHERE tenant_id=? AND community_id=? AND id=? AND enabled=TRUE"+s.lock(), chat.TenantID, chat.CommunityID, chat.ID)
		if e != nil {
			return e
		}
		var id string
		if e = r.Scan(&id); errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		r, e = tx.QueryRowContext(ctx, "SELECT ordinal FROM workflow_join_receipts WHERE tenant_id=? AND community_id=? AND asset_id=? AND bucket=? AND stream=? AND delivery=?", append(args, delivery)...)
		if e != nil {
			return e
		}
		var ordinal int64
		if e = r.Scan(&ordinal); e == nil {
			return nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		r, e = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(ordinal),0)+1 FROM workflow_join_receipts WHERE tenant_id=? AND community_id=? AND asset_id=? AND bucket=? AND stream=?", args...)
		if e != nil {
			return e
		}
		if e = r.Scan(&ordinal); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO workflow_join_receipts(tenant_id,community_id,asset_id,bucket,stream,delivery,ordinal) VALUES(?,?,?,?,?,?,?)", append(args, delivery, ordinal)...)
		if e != nil {
			return e
		}
		return s.signal(ctx, tx, chat, MemberJoined, fmt.Sprintf("join/%d/%d/%d", user, at, ordinal), sample, at)
	})
}
func (s *Store) Reported(ctx context.Context, tx *database.TenantTx, chat tenant.ManagedChat, command int64) error {
	return s.signal(ctx, tx, chat, GuardReport, fmt.Sprintf("report/%d", command), "managed report")
}
func (s *Store) WikiClassification(ctx context.Context, tx *sql.Tx, space, job string, paragraph int, status string, ref wikispaces.Evidence) error {
	asset := ref.AssetID
	tc, e := tenant.RequireContext(ctx)
	if e != nil {
		return e
	}
	var chat tenant.ManagedChat
	e = tx.QueryRowContext(ctx, "SELECT id,tenant_id,community_id,telegram_chat_id FROM managed_chats WHERE tenant_id=? AND community_id=? AND id=? AND enabled=TRUE", tc.TenantID, tc.CommunityID, asset).Scan(&chat.ID, &chat.TenantID, &chat.CommunityID, &chat.TelegramChatID)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	id := fmt.Sprintf("wiki/%s/%d", job, paragraph)
	if e = s.signal(ctx, sqlEventTx{tx}, chat, AIClassified, id, "wiki "+status); e != nil {
		return e
	}
	_, e = tx.ExecContext(ctx, `UPDATE workflow_signals SET space_id=?,source_message=?,source_revision=?,grant_version=?,source_epoch=?
 WHERE tenant_id=? AND community_id=? AND asset_id=? AND kind=? AND source_key=? AND space_id=''`, space, ref.MessageID, ref.Revision, ref.GrantVersion, ref.SourceEpoch, tc.TenantID, tc.CommunityID, asset, AIClassified, fmt.Sprintf("%x", sha256.Sum256([]byte(id))))
	return e
}
func (s *Store) LegacyGuardSignal(ctx context.Context, tx *sql.Tx, caseID, verdict, category string) error {
	if tc, ok := tenant.FromContext(ctx); ok && tc.TenantID != tenant.DefaultTenantID {
		return nil
	}
	var chat tenant.ManagedChat
	// Legacy policy belongs exclusively to the original installation and cannot
	// produce a signal for another tenant that subsequently binds the same chat.
	e := tx.QueryRowContext(ctx, `SELECT m.id,m.tenant_id,m.community_id,m.telegram_chat_id FROM moderation_cases c JOIN managed_chats m ON m.tenant_id=c.tenant_id AND m.telegram_chat_id=c.chat_id AND m.enabled=TRUE
 WHERE c.tenant_id=? AND c.id=?`, tenant.DefaultTenantID, caseID).Scan(&chat.ID, &chat.TenantID, &chat.CommunityID, &chat.TelegramChatID)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: chat.TenantID, CommunityID: chat.CommunityID})
	if verdict == "" {
		return s.signal(ctx, sqlEventTx{tx}, chat, GuardReport, "legacy-report/"+caseID, "report")
	}
	if verdict != "violation" && verdict != "benign" && verdict != "uncertain" {
		return nil
	}
	// Admit only classifications whose original report was witnessed inside
	// this exact binding. Rebinding even within one tenant cannot move a case.
	var witnessed int
	e = tx.QueryRowContext(ctx, "SELECT 1 FROM workflow_signals WHERE tenant_id=? AND community_id=? AND asset_id=? AND kind=? AND source_key=?", chat.TenantID, chat.CommunityID, chat.ID, GuardReport, fmt.Sprintf("%x", sha256.Sum256([]byte("legacy-report/"+caseID)))).Scan(&witnessed)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	switch category {
	case "spam", "scam", "malware", "harassment", "other", "rule_match":
	default:
		category = ""
	}
	return s.signal(ctx, sqlEventTx{tx}, chat, AIClassified, "legacy-verdict/"+caseID, strings.TrimSpace("guard "+verdict+" "+category))
}
