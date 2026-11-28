package billing

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

// ProcessRecurring discovers routing identifiers only. Each cash operation rechecks
// the quote, consent, lifecycle, available funds, or authoritative provider state.
func (r *PaymentRouter) ProcessRecurring(ctx context.Context) error {
	s := r.billing
	now := s.nowFn().Unix()
	type job struct{ tid, id, kind string }
	var jobs []job
	collect := func(q string) error {
		rows, err := s.platform.Raw().QueryContext(ctx, q, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var j job
			if err := rows.Scan(&j.tid, &j.id, &j.kind); err != nil {
				return err
			}
			jobs = append(jobs, j)
		}
		return rows.Err()
	}
	p, _ := r.stripe()
	if p != nil {
		if err := collect(`SELECT m.tenant_id,m.id,m.state FROM billing_autopay_consents m JOIN tenants t ON t.id=m.tenant_id AND t.status='active' WHERE m.active_marker=1 AND m.state IN ('active','setup') AND m.next_at<=? ORDER BY m.next_at,m.id LIMIT 32`); err != nil {
			return err
		}
		if err := collect(`SELECT tenant_id,order_id,'charge' FROM billing_auto_charges WHERE state IN ('new','creating','prepared','confirming','pending','review') AND next_at<=? ORDER BY next_at,order_id LIMIT 32`); err != nil {
			return err
		}
		if err := collect(`SELECT COALESCE(tenant_id,''),object_id,'adjust' FROM billing_stripe_adjustments WHERE state='pending' AND next_at<=? ORDER BY next_at,object_id LIMIT 32`); err != nil {
			return err
		}
	}
	provider, _ := r.hasProvider(PaymentProviderPaddle)
	paddle, _ := provider.(*PaddleCheckout)
	if paddle != nil {
		if err := collect(`SELECT tenant_id,transaction_id,'paddle_adjustment' FROM billing_paddle_adjustments WHERE state='pending' AND next_at<=? ORDER BY next_at,transaction_id LIMIT 32`); err != nil {
			return err
		}
	}
	if err := collect(`SELECT r.tenant_id,r.tenant_id,'renew' FROM billing_wallet_renewals r JOIN tenants t ON t.id=r.tenant_id AND t.status='active' WHERE r.state='active' AND r.next_at<=? ORDER BY r.next_at,r.tenant_id LIMIT 32`); err != nil {
		return err
	}
	var first error
	for _, j := range jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		work := tenant.WithContext(ctx, tenant.Context{TenantID: j.tid})
		var err error
		switch j.kind {
		case "active":
			err = r.reserveAuto(work, j.id)
		case "setup":
			// Lease this harmless SetupIntent GET so a slow/unavailable gateway cannot starve the queue.
			res, e := s.scoped.ExecContext(work, `UPDATE billing_autopay_consents SET next_at=? WHERE tenant_id=? AND id=? AND state='setup' AND next_at<=?`, now+300, j.tid, j.id, now)
			err = e
			if err == nil {
				n, e := res.RowsAffected()
				err = e
				if n != 0 && err == nil {
					var session string
					row, e := s.scoped.QueryRowContext(work, `SELECT checkout_id FROM billing_autopay_consents WHERE tenant_id=? AND id=?`, j.tid, j.id)
					if e == nil {
						e = row.Scan(&session)
					}
					if e == nil {
						e = r.refreshSetup(work, p, session)
					}
					err = e
				}
			}
		case "charge":
			err = r.processCharge(work, p, j.id)
		case "adjust":
			err = r.reconcileAdjustment(ctx, p, j.id)
		case "paddle_adjustment":
			err = r.reconcilePaddleAdjustment(work, paddle, j.id)
		case "renew":
			err = s.renewWallet(work)
		}
		if err != nil && first == nil {
			first = err
		}
	}
	if stars := r.starsCheckout(); stars != nil && ctx.Err() == nil {
		if err := r.reconcileStarsHistory(ctx, stars); err != nil && first == nil {
			first = err
		}
	}
	return first
}
func (r *PaymentRouter) RunRecurring(ctx context.Context, log *slog.Logger) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if err := r.ProcessRecurring(ctx); err != nil && ctx.Err() == nil {
			log.Warn("支付作业暂缓", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type Notice struct {
	ID           string                 `json:"id"`
	Kind         string                 `json:"kind"`
	Ref          string                 `json:"ref"`
	Amount       int64                  `json:"amount_micros"`
	Currency     string                 `json:"currency"`
	Created      int64                  `json:"created_at"`
	Read         bool                   `json:"read"`
	ForwardUsage *ForwardingUsageNotice `json:"forward_usage,omitempty"`
}
type PaymentLine struct {
	ID        string `json:"id"`
	Provider  string `json:"provider"`
	State     string `json:"state"`
	Amount    int64  `json:"amount_micros"`
	Currency  string `json:"currency"`
	Loss      int64  `json:"loss_micros"`
	TermState string `json:"term_state,omitempty"`
	Created   string `json:"created_at"`
}
type RecurringSummary struct {
	Stripe  bool          `json:"stripe"`
	Auto    AutoState     `json:"auto"`
	Renewal Renewal       `json:"renewal"`
	Orders  []PaymentLine `json:"orders"`
	Notices []Notice      `json:"notices"`
	Unread  int           `json:"unread"`
}

func (r *PaymentRouter) Summary(ctx context.Context) (RecurringSummary, error) {
	o := RecurringSummary{Stripe: r.StripeCheckoutEnabled(), Auto: AutoState{State: "off"}, Orders: []PaymentLine{}, Notices: []Notice{}}
	s := r.billing
	err := s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		tid := tx.TenantID()
		row, err := tx.QueryRowContext(ctx, `SELECT id,state,threshold_cents,amount_cents,monthly_cap_cents,accepted_at,failures,next_at FROM billing_autopay_consents
		 WHERE tenant_id=? ORDER BY active_marker DESC,created_at DESC,id DESC LIMIT 1`, tid)
		if err != nil {
			return err
		}
		if err = row.Scan(&o.Auto.ID, &o.Auto.State, &o.Auto.Threshold, &o.Auto.Amount, &o.Auto.MonthlyCap, &o.Auto.Accepted, &o.Auto.Failures, &o.Auto.Next); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		o.Renewal, err = s.renewal(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT o.id,o.provider,COALESCE(c.state,o.status),o.amount_micros,o.currency,
		 COALESCE(l.loss_micros,a.refund_micros+a.dispute_micros,x.refund_micros,0),
		 COALESCE(NULLIF(l.term_state,''),NULLIF(a.term_state,''),x.term_state,''),CAST(o.created_at AS CHAR)
		 FROM payment_orders o LEFT JOIN billing_auto_charges c ON c.order_id=o.id AND c.tenant_id=o.tenant_id
		 LEFT JOIN billing_stripe_links l ON l.order_id=o.id AND l.tenant_id=o.tenant_id
		 LEFT JOIN billing_paddle_adjustments a ON a.order_id=o.id AND a.tenant_id=o.tenant_id
		 LEFT JOIN billing_stars_checkouts x ON x.order_id=o.id AND x.tenant_id=o.tenant_id
		 WHERE o.tenant_id=? ORDER BY o.created_at DESC,o.id DESC LIMIT 50`, tid)
		if err != nil {
			return err
		}
		for rows.Next() {
			var v PaymentLine
			if err := rows.Scan(&v.ID, &v.Provider, &v.State, &v.Amount, &v.Currency, &v.Loss, &v.TermState, &v.Created); err != nil {
				rows.Close()
				return err
			}
			o.Orders = append(o.Orders, v)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, `SELECT n.id,n.kind,n.reference_id,n.amount_micros,n.created_at,(n.read_at>0),n.forward_usage_json,COALESCE(o.currency,'USD')
			FROM billing_notices n LEFT JOIN payment_orders o ON o.tenant_id=n.tenant_id AND o.id=n.reference_id
			WHERE n.tenant_id=? ORDER BY (n.read_at=0) DESC,n.created_at DESC,n.id DESC LIMIT 50`, tid)
		if err != nil {
			return err
		}
		for rows.Next() {
			var v Notice
			var forwardUsage sql.NullString
			if err = rows.Scan(&v.ID, &v.Kind, &v.Ref, &v.Amount, &v.Created, &v.Read, &forwardUsage, &v.Currency); err != nil {
				rows.Close()
				return err
			}
			if forwardUsage.Valid {
				if err = json.Unmarshal([]byte(forwardUsage.String), &v.ForwardUsage); err != nil {
					rows.Close()
					return err
				}
			}
			o.Notices = append(o.Notices, v)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		row, err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM billing_notices WHERE tenant_id=? AND read_at=0`, tid)
		if err != nil {
			return err
		}
		return row.Scan(&o.Unread)
	})
	return o, err
}
func (s *Service) ReadNotices(ctx context.Context, ids []string) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if len(ids) < 1 || len(ids) > 50 {
		return ErrInvalidQuote
	}
	args := []any{s.nowFn().Unix(), tid}
	for _, id := range ids {
		if !tenantPublicID.MatchString(id) {
			return ErrInvalidQuote
		}
		args = append(args, id)
	}
	_, err = s.scoped.ExecContext(ctx, `UPDATE billing_notices SET read_at=? WHERE tenant_id=? AND read_at=0 AND id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+")", args...)
	return err
}
func (s *Service) UnreadNotices(ctx context.Context) (int, error) {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return 0, err
	}
	var n int
	row, err := s.scoped.QueryRowContext(ctx, `SELECT COUNT(*) FROM billing_notices WHERE tenant_id=? AND read_at=0`, tid)
	if err == nil {
		err = row.Scan(&n)
	}
	return n, err
}
func csvText(v string) string {
	s := strings.TrimLeftFunc(v, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) })
	if s != "" && strings.ContainsAny(s[:1], "=+-@") {
		return "'" + v
	}
	if strings.HasPrefix(v, "\t") || strings.HasPrefix(v, "\r") || strings.HasPrefix(v, "\n") {
		return "'" + v
	}
	return v
}
func (s *Service) Export(ctx context.Context, dst io.Writer, from, to time.Time, kind string) error {
	tid, err := tenant.RequireTenantID(ctx)
	if err != nil {
		return err
	}
	if to.Before(from) || to.Sub(from) > 365*24*time.Hour {
		return ErrInvalidQuote
	}
	var q string
	var header []string
	var signed map[int]bool
	switch kind {
	case "ledger":
		header = []string{"record_id", "utc", "type", "amount_micros", "balance_after_micros", "reference", "note"}
		signed = map[int]bool{3: true, 4: true}
		q = `SELECT public_id,CAST(created_at AS CHAR),entry_type,amount_micros,balance_after_micros,reference_id,note FROM usage_ledger WHERE tenant_id=? AND created_at>=? AND created_at<? ORDER BY id`
	case "usage":
		header = []string{"record_id", "utc", "feature", "community_id", "asset_id", "mode", "model", "source", "input_tokens", "output_tokens", "cost_micros"}
		signed = map[int]bool{8: true, 9: true, 10: true}
		q = `SELECT public_id,CAST(created_at AS CHAR),feature_code,community_id,managed_chat_id,billing_mode,model,usage_source,input_tokens,output_tokens,total_cost_micros FROM ai_usage_records WHERE tenant_id=? AND created_at>=? AND created_at<? ORDER BY id`
	case "payments":
		header = []string{"order_id", "utc", "provider", "status", "quoted_micros", "net_reversed_micros", "wallet_reversal_micros", "currency"}
		signed = map[int]bool{4: true, 5: true, 6: true}
		q = `SELECT o.id,CAST(o.created_at AS CHAR),o.provider,COALESCE(c.state,o.status),o.amount_micros,
			COALESCE(l.loss_micros,a.refund_micros+a.dispute_micros,x.refund_micros,0),COALESCE(l.wallet_debit,0),o.currency
			FROM payment_orders o LEFT JOIN billing_stripe_links l ON l.tenant_id=o.tenant_id AND l.order_id=o.id
			LEFT JOIN billing_auto_charges c ON c.tenant_id=o.tenant_id AND c.order_id=o.id
			LEFT JOIN billing_paddle_adjustments a ON a.tenant_id=o.tenant_id AND a.order_id=o.id
			LEFT JOIN billing_stars_checkouts x ON x.tenant_id=o.tenant_id AND x.order_id=o.id
			WHERE o.tenant_id=? AND o.created_at>=? AND o.created_at<? ORDER BY o.created_at,o.id`
	case "adjustments":
		header = []string{"record_id", "unix_utc", "order_id", "revision", "type", "payment_change_micros", "wallet_change_micros", "reference", "provider", "currency"}
		signed = map[int]bool{1: true, 3: true, 5: true, 6: true}
		q = `SELECT m.id,m.created_at,m.order_id,m.revision,m.kind,m.amount_micros,m.wallet_change,m.object_id,o.provider,o.currency
			FROM billing_payment_movements m JOIN payment_orders o ON o.tenant_id=m.tenant_id AND o.id=m.order_id
			WHERE m.tenant_id=? AND m.created_at>=? AND m.created_at<? ORDER BY m.created_at,m.id`
	default:
		return ErrInvalidQuote
	}
	var low, high any = from.UTC().Format(callTimeLayout), to.AddDate(0, 0, 1).UTC().Format(callTimeLayout)
	if kind == "adjustments" {
		low, high = from.Unix(), to.AddDate(0, 0, 1).Unix()
	}
	rows, err := s.scoped.QueryContext(ctx, q, tid, low, high)
	if err != nil {
		return err
	}
	defer rows.Close()
	w := csv.NewWriter(dst)
	w.UseCRLF = true
	if err = w.Write(header); err != nil {
		return err
	}
	for rows.Next() {
		fields := make([]string, len(header))
		args := make([]any, len(fields))
		for i := range fields {
			args[i] = &fields[i]
		}
		if err := rows.Scan(args...); err != nil {
			return err
		}
		for i, v := range fields {
			if signed[i] {
				if _, err := strconv.ParseInt(v, 10, 64); err != nil {
					return err
				}
			} else {
				fields[i] = csvText(v)
			}
		}
		if err = w.Write(fields); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	w.Flush()
	return w.Error()
}
