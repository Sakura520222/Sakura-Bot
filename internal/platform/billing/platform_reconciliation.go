package billing

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

var ErrReconciliationDateRange = errors.New("invalid reconciliation date range")

type ReconciliationGroup struct {
	Source       string  `json:"source"`
	Provider     string  `json:"provider"`
	Currency     string  `json:"currency"`
	Code         string  `json:"code"`
	Count        int64   `json:"count"`
	AmountMicros string  `json:"amount_micros"`
	WalletMicros *string `json:"wallet_micros,omitempty"`
}

type ReconciliationWallets struct {
	Count          int64  `json:"count"`
	BalanceMicros  string `json:"balance_micros"`
	ReservedMicros string `json:"reserved_micros"`
}

type LateProviderEvent struct {
	Reference    string    `json:"reference"`
	Provider     string    `json:"provider"`
	Kind         string    `json:"kind"`
	Currency     string    `json:"currency"`
	AmountMicros string    `json:"amount_micros"`
	ReceivedAt   time.Time `json:"received_at"`
}

type PlatformReconciliation struct {
	From               string                `json:"from"`
	To                 string                `json:"to"`
	SnapshotAt         time.Time             `json:"snapshot_at"`
	Wallets            ReconciliationWallets `json:"wallets"`
	Orders             []ReconciliationGroup `json:"orders"`
	Ledger             []ReconciliationGroup `json:"ledger"`
	Adjustments        []ReconciliationGroup `json:"adjustments"`
	LateProviderEvents []LateProviderEvent   `json:"late_provider_events"`
}

// ReconcilePlatform reads grouped financial data and anonymous late receipts from one consistent snapshot.
// Offboarding copies the financial rows and changes the tenant to deleting in
// the same transaction. From that point the retained copy is authoritative.
func (s *Service) ReconcilePlatform(ctx context.Context, fromDate, toDate string) (*PlatformReconciliation, error) {
	from, errFrom := time.Parse(time.DateOnly, fromDate)
	to, errTo := time.Parse(time.DateOnly, toDate)
	end := to.AddDate(0, 0, 1)
	if errFrom != nil || errTo != nil || from.Year() < 1000 || end.Year() > 9999 ||
		to.Before(from) || to.Sub(from) > 365*24*time.Hour {
		return nil, ErrReconciliationDateRange
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if s.dialect == database.DialectMySQL {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.platform.Raw().BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	report := &PlatformReconciliation{
		From: fromDate, To: toDate, SnapshotAt: s.nowFn().UTC(),
		Orders: []ReconciliationGroup{}, Ledger: []ReconciliationGroup{}, Adjustments: []ReconciliationGroup{},
		LateProviderEvents: []LateProviderEvent{},
	}
	//nolint:tenantsql // The platform-owner report reads aggregate wallet totals without selecting tenant IDs.
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(a.available_balance_micros),0),COALESCE(SUM(a.reserved_exposure_micros),0)
		FROM billing_accounts a JOIN tenants t ON t.id=a.tenant_id WHERE t.status<>'deleting'`).
		Scan(&report.Wallets.Count, &report.Wallets.BalanceMicros, &report.Wallets.ReservedMicros)
	if err != nil {
		return nil, err
	}
	low, high := from.Format(callTimeLayout), end.Format(callTimeLayout)
	for _, q := range []struct {
		query  string
		source string
		args   []any
	}{
		{`SELECT 'payment',o.provider,o.currency,o.status,COUNT(*),SUM(o.amount_micros),SUM(o.credits_micros)
			FROM payment_orders o JOIN tenants t ON t.id=o.tenant_id
			WHERE o.created_at>=? AND o.created_at<? AND t.status<>'deleting'
			GROUP BY o.provider,o.currency,o.status ORDER BY o.provider,o.currency,o.status`, "live", []any{low, high}},
		{`SELECT 'ledger','','USD',l.entry_type,COUNT(*),SUM(l.amount_micros),NULL
			FROM usage_ledger l JOIN tenants t ON t.id=l.tenant_id
			WHERE l.created_at>=? AND l.created_at<? AND t.status<>'deleting'
			GROUP BY l.entry_type ORDER BY l.entry_type`, "live", []any{low, high}},
		{`SELECT 'payment_adjustment',o.provider,o.currency,m.kind,COUNT(*),SUM(m.amount_micros),SUM(m.wallet_change)
			FROM billing_payment_movements m JOIN payment_orders o ON o.tenant_id=m.tenant_id AND o.id=m.order_id
			JOIN tenants t ON t.id=m.tenant_id
			WHERE m.created_at>=? AND m.created_at<? AND t.status<>'deleting'
			GROUP BY o.provider,o.currency,m.kind ORDER BY o.provider,o.currency,m.kind`, "live", []any{from.Unix(), end.Unix()}},
		{`SELECT category,provider,currency,event_type,COUNT(*),SUM(amount_micros),
			SUM(CASE WHEN category='ledger' THEN NULL ELSE balance_micros END)
			FROM erased_financial_records
			WHERE (purge_after=0 OR purge_after>?) AND
				((category IN ('payment','ledger') AND event_time>=? AND event_time<?) OR
				(category='payment_adjustment' AND CAST(event_time AS SIGNED)>=? AND CAST(event_time AS SIGNED)<?))
			GROUP BY category,provider,currency,event_type ORDER BY category,provider,currency,event_type`,
			"retained", []any{report.SnapshotAt.Unix(), low, high, from.Unix(), end.Unix()}},
	} {
		//nolint:tenantsql // Static platform-wide aggregates are guarded by the platform-owner endpoint.
		rows, err := tx.QueryContext(ctx, q.query, q.args...)
		if err != nil {
			return nil, err
		}
		err = report.readGroups(rows, q.source)
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	if err := report.readLateProviderEvents(ctx, tx, from, end); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return report, nil
}

func (r *PlatformReconciliation) readLateProviderEvents(ctx context.Context, tx *sql.Tx, from, end time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT record_ref,provider,event_type,currency,amount_micros,event_time
		FROM erased_financial_records
		WHERE category='late_provider_event' AND (purge_after=0 OR purge_after>?)
			AND event_time>=? AND event_time<? AND event_type IN ('paid','refund','dispute','dispute_reversal')
		ORDER BY event_time DESC,record_ref DESC LIMIT 50`,
		r.SnapshotAt.Unix(), from.Format(time.RFC3339), end.Format(time.RFC3339))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var event LateProviderEvent
		var received string
		if err := rows.Scan(&event.Reference, &event.Provider, &event.Kind, &event.Currency, &event.AmountMicros, &received); err != nil {
			return err
		}
		// Only the derived receipt digest may leave the archive.
		if len(event.Reference) != 64 || strings.Trim(event.Reference, "0123456789abcdef") != "" {
			continue
		}
		event.ReceivedAt, err = time.Parse(time.RFC3339, received)
		if err != nil {
			continue
		}
		r.LateProviderEvents = append(r.LateProviderEvents, event)
	}
	return rows.Err()
}

func (r *PlatformReconciliation) readGroups(rows *sql.Rows, source string) error {
	for rows.Next() {
		g := ReconciliationGroup{Source: source}
		var category string
		if err := rows.Scan(&category, &g.Provider, &g.Currency, &g.Code, &g.Count, &g.AmountMicros, &g.WalletMicros); err != nil {
			return err
		}
		switch category {
		case "payment":
			r.Orders = append(r.Orders, g)
		case "ledger":
			r.Ledger = append(r.Ledger, g)
		case "payment_adjustment":
			r.Adjustments = append(r.Adjustments, g)
		}
	}
	return rows.Err()
}

func (r *PlatformReconciliation) WriteCSV(dst io.Writer) error {
	w := csv.NewWriter(dst)
	w.UseCRLF = true
	if err := w.Write([]string{"from_utc", "through_utc", "snapshot_utc", "category", "source", "provider", "currency", "type", "count", "amount_micros", "wallet_micros"}); err != nil {
		return err
	}
	snapshot := r.SnapshotAt.Format(time.RFC3339Nano)
	for _, section := range []struct {
		category string
		groups   []ReconciliationGroup
	}{
		{"wallets", []ReconciliationGroup{
			{Source: "live", Currency: "USD", Code: "available_balance", Count: r.Wallets.Count, AmountMicros: r.Wallets.BalanceMicros},
			{Source: "live", Currency: "USD", Code: "reserved_exposure", Count: r.Wallets.Count, AmountMicros: r.Wallets.ReservedMicros},
		}},
		{"orders", r.Orders}, {"ledger", r.Ledger}, {"adjustments", r.Adjustments},
	} {
		for _, g := range section.groups {
			wallet := ""
			if g.WalletMicros != nil {
				wallet = *g.WalletMicros
			}
			if err := w.Write([]string{r.From, r.To, snapshot, section.category, g.Source, csvText(g.Provider),
				csvText(g.Currency), csvText(g.Code), strconv.FormatInt(g.Count, 10), g.AmountMicros, wallet}); err != nil {
				return err
			}
		}
	}
	w.Flush()
	return w.Error()
}
