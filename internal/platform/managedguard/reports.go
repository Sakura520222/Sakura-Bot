package managedguard

import (
	"context"
	"database/sql"
	"errors"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// Report creates a reviewable case. A member report never schedules enforcement.
func (s *Store) Report(ctx context.Context, chat tenant.ManagedChat, bot, reporter, command, target, at int64, emit func(context.Context, *database.TenantTx, tenant.ManagedChat, int64) error) error {
	if e := scope(ctx, chat); e != nil {
		return e
	}
	if reporter <= 0 || command <= 0 || target <= 0 || target >= command || bot <= 0 || emit == nil {
		return ErrPolicy
	}
	return s.db.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if e := s.lock(ctx, tx, chat); e != nil {
			return e
		}
		p, e := readPolicy(ctx, tx, chat)
		if e != nil {
			return e
		}
		if p.Mode == "off" || at < p.EnabledSince {
			return nil
		}
		r, e := tx.QueryRowContext(ctx, "SELECT 1 FROM managed_guard_reports WHERE tenant_id=? AND community_id=? AND asset_id=? AND command_id=?", chat.TenantID, chat.CommunityID, chat.ID, command)
		if e != nil {
			return e
		}
		var one int
		if e = r.Scan(&one); e == nil {
			return nil
		} else if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO managed_guard_reports(tenant_id,community_id,asset_id,command_id,target_id,reporter_id,created_at) VALUES(?,?,?,?,?,?,?)`, chat.TenantID, chat.CommunityID, chat.ID, command, target, reporter, s.now().Unix())
		if e != nil {
			return e
		}
		c, e := getCase(ctx, tx, chat, target)
		if errors.Is(e, sql.ErrNoRows) {
			c.ID = database.NewUUIDv7Hex()
			_, e = tx.ExecContext(ctx, `INSERT INTO managed_guard_cases(tenant_id,community_id,managed_chat_id,id,message_id,sender_id,bot_id,update_id,source_time,policy_revision,rule_id,target,evidence,status,reviewed,updated_at)
 VALUES(?,?,?,?,?,0,?,?,0,?,'member-report','message','','reported',FALSE,?)`, chat.TenantID, chat.CommunityID, chat.ID, c.ID, target, bot, command, p.Revision, s.now().Unix())
		} else if e == nil {
			// Preserve enforcement state and its version fence. A fresh report
			// still brings the message back to the human review queue.
			_, e = tx.ExecContext(ctx, "UPDATE managed_guard_cases SET status=CASE WHEN status IN ('clean','cleared') THEN 'reported' ELSE status END,reviewed=FALSE,updated_at=? WHERE tenant_id=? AND community_id=? AND managed_chat_id=? AND id=?", s.now().Unix(), chat.TenantID, chat.CommunityID, chat.ID, c.ID)
		}
		if e != nil {
			return e
		}
		if e = s.audit(ctx, tx, chat, "report.received", c.ID, p.Revision); e != nil {
			return e
		}
		return emit(ctx, tx, chat, command)
	})
}
