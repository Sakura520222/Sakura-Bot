package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"net/url"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

const AutoTermsVersion = "wallet-auto-v1"

var ErrAutoConsent = errors.New("需要有效的租户所有者扣款授权或限额")

type AutoTerms struct {
	Threshold  int64  `json:"threshold_cents"`
	Amount     int64  `json:"amount_cents"`
	MonthlyCap int64  `json:"monthly_cap_cents"`
	Terms      string `json:"terms_version"`
	Agree      bool   `json:"agree"`
}
type AutoState struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	Threshold  int64  `json:"threshold_cents"`
	Amount     int64  `json:"amount_cents"`
	MonthlyCap int64  `json:"monthly_cap_cents"`
	Accepted   int64  `json:"accepted_at"`
	Failures   int    `json:"failures"`
	Next       int64  `json:"next_at"`
}
type mandate struct {
	AutoState
	tid, actor, customer, method, checkout string
	created                                int64
}

func (s *Service) owner(ctx context.Context, tx *database.TenantTx, actor string) error {
	row, err := tx.QueryRowContext(ctx, `SELECT m.user_id FROM tenant_members m JOIN tenants t ON t.id=m.tenant_id AND t.status='active' JOIN platform_users u ON u.id=m.user_id AND u.status='active'
	 WHERE m.tenant_id=? AND m.user_id=? AND m.role='tenant_owner' AND m.status='active'`+s.forUpdateSuffix(), tx.TenantID(), actor)
	if err != nil {
		return err
	}
	var id string
	err = row.Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAutoConsent
	}
	return err
}
func (r *PaymentRouter) stripe() (*StripeCheckout, error) {
	p, _ := r.hasProvider(PaymentProviderStripe)
	native, ok := p.(*StripeCheckout)
	if !ok {
		return nil, ErrUnknownPaymentProvider
	}
	return native, nil
}
func (s *Service) notice(ctx context.Context, tx *database.TenantTx, kind, ref, key string, amount int64) error {
	if len(key) > 160 {
		digest := sha256.Sum256([]byte(key))
		key = kind + ":" + hex.EncodeToString(digest[:])
	}
	end := " ON DUPLICATE KEY UPDATE id=id"
	if s.dialect == database.DialectSQLite {
		end = " ON CONFLICT(tenant_id,dedupe_key) DO NOTHING"
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO billing_notices(id,tenant_id,kind,reference_id,amount_micros,dedupe_key,created_at) VALUES(?,?,?,?,?,?,?)`+end, database.NewUUIDv7Hex(), tx.TenantID(), kind, ref, amount, key, s.nowFn().Unix())
	return err
}
func (s *Service) mandate(ctx context.Context, tx *database.TenantTx, id string) (mandate, error) {
	var m mandate
	row, err := tx.QueryRowContext(ctx, `SELECT id,tenant_id,actor_id,threshold_cents,amount_cents,monthly_cap_cents,state,customer_id,COALESCE(checkout_id,''),method_id,created_at,accepted_at,failures,next_at FROM billing_autopay_consents WHERE tenant_id=? AND id=?`+s.forUpdateSuffix(), tx.TenantID(), id)
	if err != nil {
		return m, err
	}
	err = row.Scan(&m.ID, &m.tid, &m.actor, &m.Threshold, &m.Amount, &m.MonthlyCap, &m.State, &m.customer, &m.checkout, &m.method, &m.created, &m.Accepted, &m.Failures, &m.Next)
	return m, err
}
func (r *PaymentRouter) StartAuto(ctx context.Context, key string, b AutoTerms) (CheckoutOrder, error) {
	var out CheckoutOrder
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return out, err
	}
	if !b.Agree || b.Terms != AutoTermsVersion || b.Threshold < 1 || b.Threshold > 1_000_000 || b.Amount < 100 || b.Amount > 1_000_000 || b.MonthlyCap < b.Amount || b.MonthlyCap > 1_000_000 || len(key) < 16 || len(key) > 64 {
		return out, ErrAutoConsent
	}
	p, err := r.stripe()
	if err != nil {
		return out, err
	}
	if _, err = r.billing.EnsureAccount(ctx); err != nil {
		return out, err
	}
	sum := sha256.Sum256([]byte("autopay:" + tc.TenantID + ":" + key))
	id := hex.EncodeToString(sum[:16])
	s := r.billing
	now := s.nowFn().Unix()
	var m mandate
	err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := s.owner(ctx, tx, tc.ActorID); err != nil {
			return err
		}
		prior, err := s.mandate(ctx, tx, id)
		if err == nil {
			if prior.actor != tc.ActorID || prior.MonthlyCap != b.MonthlyCap || prior.Amount != b.Amount || prior.Threshold != b.Threshold || (prior.State != "creating" && prior.State != "setup") || now-prior.created >= 20*3600 {
				return ErrAutoConsent
			}
			m = prior
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE billing_autopay_consents SET state='revoked',active_marker=NULL WHERE tenant_id=? AND active_marker=1`, tc.TenantID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE billing_accounts SET auto_topup_enabled=FALSE WHERE tenant_id=?`, tc.TenantID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO billing_autopay_consents(id,tenant_id,actor_id,terms_version,threshold_cents,amount_cents,monthly_cap_cents,state,active_marker,next_at,created_at)
		 VALUES(?,?,?,?,?,?,?,'creating',1,?,?)`, id, tc.TenantID, tc.ActorID, b.Terms, b.Threshold, b.Amount, b.MonthlyCap, now, now)
		return err
	})
	if err != nil {
		return out, err
	}
	customer, session, link, err := p.setup(ctx, id, b.Amount, b.Threshold, b.MonthlyCap)
	if err != nil {
		return out, err
	}
	if m.checkout != "" && m.checkout != session {
		return out, ErrPaymentOrderMismatch
	}
	err = s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		m, err := s.mandate(ctx, tx, id)
		if err != nil {
			return err
		}
		if m.State != "creating" && m.State != "setup" {
			return ErrAutoConsent
		}
		_, err = tx.ExecContext(ctx, `UPDATE billing_autopay_consents SET state='setup',customer_id=?,checkout_id=?,next_at=? WHERE tenant_id=? AND id=?`, customer, session, now+300, tc.TenantID, id)
		return err
	})
	return CheckoutOrder{ID: id, ExternalID: session, URL: link}, err
}
func (r *PaymentRouter) DisableAuto(ctx context.Context) error {
	tc, err := tenant.RequireContext(ctx)
	if err != nil {
		return err
	}
	return r.billing.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		if err := r.billing.owner(ctx, tx, tc.ActorID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE billing_autopay_consents SET active_marker=NULL,state='revoked' WHERE tenant_id=? AND active_marker=1`, tc.TenantID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE billing_accounts SET auto_topup_enabled=FALSE WHERE tenant_id=?`, tc.TenantID)
		return err
	})
}
func (r *PaymentRouter) refreshSetup(ctx context.Context, p *StripeCheckout, session string) error {
	s := r.billing
	var tid, id string
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT tenant_id,id FROM billing_autopay_consents WHERE checkout_id=?`, session).Scan(&tid, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPaymentOrderNotFound
	}
	if err != nil {
		return err
	}
	ctx = tenant.WithContext(ctx, tenant.Context{TenantID: tid})
	var official setupSession
	if err = p.api(ctx, "GET", "checkout/sessions/"+session, "", url.Values{"expand[]": {"setup_intent"}}, &official); err != nil {
		return err
	}
	if official.ID != session || official.Mode != "setup" || official.Metadata["sakura_consent"] != id {
		return ErrPaymentOrderMismatch
	}
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		m, err := s.mandate(ctx, tx, id)
		if err != nil {
			return err
		}
		if m.State != "setup" {
			return nil
		}
		now := s.nowFn().Unix()
		if official.Status == "expired" {
			_, err = tx.ExecContext(ctx, `UPDATE billing_autopay_consents SET state='expired',active_marker=NULL WHERE tenant_id=? AND id=?`, tid, id)
			return err
		}
		if official.Status != "complete" {
			_, err = tx.ExecContext(ctx, `UPDATE billing_autopay_consents SET next_at=? WHERE tenant_id=? AND id=?`, now+300, tid, id)
			return err
		}
		setup := official.Setup
		if m.customer != string(official.Customer) || string(setup.Customer) != m.customer || setup.Usage != "off_session" || setup.Status != "succeeded" || !validStripeID(setup.ID, "seti_") || !validStripeID(string(setup.Method), "pm_") || setup.Metadata["sakura_consent"] != id {
			return ErrPaymentOrderMismatch
		}
		if err = s.owner(ctx, tx, m.actor); err != nil {
			if errors.Is(err, ErrAutoConsent) {
				return r.pauseAuto(ctx, tx, m, "owner_changed", id)
			}
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE billing_autopay_consents SET state='active',method_id=?,setup_id=?,accepted_at=?,next_at=? WHERE tenant_id=? AND id=?`, string(setup.Method), setup.ID, now, now, tid, id)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE billing_accounts SET auto_topup_enabled=TRUE,auto_topup_threshold_micros=?,auto_topup_amount_micros=? WHERE tenant_id=?`, m.Threshold*10000, m.Amount*10000, tid); err != nil {
			return err
		}
		return s.notice(ctx, tx, "autopay_enabled", id, "enabled:"+id, m.MonthlyCap*10000)
	})
}
func (r *PaymentRouter) reserveAuto(ctx context.Context, id string) error {
	s := r.billing
	return s.scoped.WithTenantTx(ctx, nil, func(tx *database.TenantTx) error {
		m, err := s.mandate(ctx, tx, id)
		if err != nil {
			return err
		}
		now := s.nowFn().UTC()
		if m.State != "active" || m.Next > now.Unix() {
			return nil
		}
		if err = s.owner(ctx, tx, m.actor); err != nil {
			if !errors.Is(err, ErrAutoConsent) {
				return err
			}
			return r.pauseAuto(ctx, tx, m, "owner_changed", m.ID)
		}
		row, err := tx.QueryRowContext(ctx, `SELECT available_balance_micros FROM billing_accounts WHERE tenant_id=?`+s.forUpdateSuffix(), m.tid)
		if err != nil {
			return err
		}
		var balance int64
		if err = row.Scan(&balance); err != nil {
			return err
		}
		next := now.Add(time.Minute)
		if balance < m.Threshold*10_000 {
			start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
			row, err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN charge_day>=? AND state NOT IN ('declined','cancelled') THEN amount_cents ELSE 0 END),0),
			 COALESCE(MAX(CASE WHEN charge_day=? OR state IN ('new','creating','prepared','confirming','pending','review') THEN 1 ELSE 0 END),0)
			 FROM billing_auto_charges WHERE tenant_id=?`, start.Format(time.DateOnly), now.Format(time.DateOnly), m.tid)
			if err != nil {
				return err
			}
			var spent int64
			var busy int
			if err = row.Scan(&spent, &busy); err != nil {
				return err
			}
			if busy == 0 && spent <= m.MonthlyCap-m.Amount {
				order := database.NewUUIDv7Hex()
				stamp := now.Format(callTimeLayout)
				_, err = tx.ExecContext(ctx, `INSERT INTO payment_orders(id,tenant_id,provider,external_order_id,external_event_id,amount_micros,currency,credits_micros,status,created_at,updated_at)
				 VALUES(?,?,'stripe',?,'',?,'USD',?,'pending',?,?)`, order, m.tid, "auto_"+order, m.Amount*10000, m.Amount*10000, stamp, stamp)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO billing_auto_charges(order_id,tenant_id,consent_id,charge_day,amount_cents,state,next_at,created_at,updated_at) VALUES(?,?,?,?,?,'new',?,?,?)`, order, m.tid, m.ID, now.Format(time.DateOnly), m.Amount, now.Unix(), now.Unix(), now.Unix())
				if err != nil {
					return err
				}
			} else if busy == 0 {
				if err = s.notice(ctx, tx, "monthly_cap", m.ID, "cap:"+m.ID+":"+start.Format("2006-01"), m.MonthlyCap*10000); err != nil {
					return err
				}
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE billing_autopay_consents SET next_at=? WHERE tenant_id=? AND id=?`, next.Unix(), m.tid, id)
		return err
	})
}
func (r *PaymentRouter) pauseAuto(ctx context.Context, tx *database.TenantTx, m mandate, why, ref string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE billing_autopay_consents SET state='paused' WHERE tenant_id=? AND id=? AND active_marker=1`, m.tid, m.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE billing_accounts SET auto_topup_enabled=FALSE WHERE tenant_id=? AND EXISTS(SELECT 1 FROM billing_autopay_consents c WHERE c.tenant_id=billing_accounts.tenant_id AND c.id=? AND c.active_marker=1 AND c.state='paused')`, m.tid, m.ID); err != nil {
		return err
	}
	return r.billing.notice(ctx, tx, why, ref, why+":"+ref, 0)
}

// Both credits and debits are signed, idempotent ledger movements. Existing callers
// of CreditTopUp still require a positive user-supplied credit.
func balanceWouldOverflow(balance, delta int64) bool {
	return delta > 0 && balance > math.MaxInt64-delta || delta < 0 && balance < math.MinInt64-delta
}
