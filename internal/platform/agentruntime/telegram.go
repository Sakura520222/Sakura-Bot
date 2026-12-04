package agentruntime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

type TelegramApproval struct{ TenantID, Actor, Tool, Args, Target string }

// TelegramRef binds the button to exactly one immutable proposal. It is not a credential.
func TelegramRef(r Run, step Step) string {
	t := lookupTool(step.Tool)
	if r.State != "approval" || r.Step != step.Number || step.State != "approval" || t == nil || t.risk != 3 {
		return ""
	}
	return fmt.Sprintf("%s_%d_%s", r.ID, step.Number, signature(t, []byte(step.Args))[:16])
}

func (s *Store) TelegramDecision(ctx context.Context, tgID int64, ref, expectedActor string, decision *bool) (TelegramApproval, error) {
	return s.telegramDecision(ctx, tgID, ref, expectedActor, decision, nil)
}

// TelegramDecisionWithReceipt commits the decision and the caller's leased
// receipt together, before any best-effort reply is sent to Telegram.
func (s *Store) TelegramDecisionWithReceipt(ctx context.Context, tgID int64, ref, expectedActor string, approve bool, finish func(context.Context, *database.TenantTx) error) (TelegramApproval, error) {
	if expectedActor == "" || finish == nil {
		return TelegramApproval{}, ErrInput
	}
	return s.telegramDecision(ctx, tgID, ref, expectedActor, &approve, finish)
}

func (s *Store) telegramDecision(ctx context.Context, tgID int64, ref, expectedActor string, decision *bool, finish func(context.Context, *database.TenantTx) error) (TelegramApproval, error) {
	var o TelegramApproval
	parts := strings.Split(ref, "_")
	if len(parts) != 3 || !validID.MatchString(parts[0]) || len(parts[2]) != 16 || tgID <= 0 {
		return o, ErrInput
	}
	step, err := strconv.Atoi(parts[1])
	if err != nil || step < 1 || step > 12 {
		return o, ErrInput
	}
	err = s.db.Raw().QueryRowContext(ctx, `SELECT tenant_id FROM agent_runs WHERE id=?`, parts[0]).Scan(&o.TenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return o, ErrMissing
	}
	if err != nil {
		return o, err
	}
	if existing, ok := tenant.FromContext(ctx); ok && existing.TenantID != o.TenantID {
		return o, ErrDenied
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: o.TenantID})
	err = s.db.Scoped().WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		r, err := s.lockedRun(ctx, tx, parts[0])
		if err != nil {
			return err
		}
		if r.State != "approval" || r.Step != step || r.Deadline <= s.now().UnixMilli() {
			return ErrConflict
		}
		row, err := tx.QueryRowContext(ctx, `SELECT i.user_id FROM user_identities i JOIN tenant_members m ON m.user_id=i.user_id
		 WHERE m.tenant_id=? AND m.status='active' AND i.provider='telegram_oidc' AND i.subject=?`+s.lock(), r.TenantID, strconv.FormatInt(tgID, 10))
		if err != nil {
			return err
		}
		if err = row.Scan(&o.Actor); errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		} else if err != nil {
			return err
		}
		if expectedActor != "" && expectedActor != o.Actor {
			return ErrDenied
		}
		role, err := s.role(ctx, tx, r.CommunityID, o.Actor)
		if err != nil {
			return err
		}
		if !can(role, rbac.PermApprovalL3, r.CommunityID, r.TenantID) {
			return ErrDenied
		}
		p, err := s.gate(ctx, tx, r)
		if err != nil {
			return err
		}
		row, err = tx.QueryRowContext(ctx, `SELECT tool_name,arguments,signature FROM agent_steps WHERE tenant_id=? AND run_id=? AND step_no=? AND risk=3 AND state='approval' AND decision=''`, r.TenantID, r.ID, step)
		if err != nil {
			return err
		}
		var sig string
		if err = row.Scan(&o.Tool, &o.Args, &sig); errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		} else if err != nil {
			return err
		}
		t := lookupTool(o.Tool)
		if t == nil || t.risk != 3 || len(sig) != 64 || sig[:16] != parts[2] || signature(t, []byte(o.Args)) != sig {
			return ErrConflict
		}
		o.Target, err = s.validTool(ctx, tx, r, p, t, json.RawMessage(o.Args))
		if err != nil {
			return err
		}
		if decision == nil {
			if s.now().UnixMilli() >= r.Deadline {
				return ErrConflict
			}
			return nil
		}
		if err := s.recordDecision(ctx, tx, r, o.Actor, step, *decision); err != nil || finish == nil {
			return err
		}
		if err := finish(ctx, tx); err != nil {
			return err
		}
		if s.now().UnixMilli() >= r.Deadline {
			return ErrConflict
		}
		return nil
	})
	return o, err
}
