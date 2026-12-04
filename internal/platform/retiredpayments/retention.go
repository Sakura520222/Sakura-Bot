// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package retiredpayments

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/crypto"
)

var ErrMismatch = errors.New("retired payment evidence does not match the archived payment")

// Reference is kept only for the duration of archive or event processing.
type Reference struct {
	Kind, ID string
	BotID    int64
}

type Snapshot struct {
	Receipt, OrderRef, Provider, Currency string
	AmountMicros                          int64
	WasPaid                               bool
	References                            []Reference
}

type Event struct {
	Provider, Kind, EventID, Currency string
	AmountMicros                      int64
	References                        []Reference
}

type Store struct {
	db   *sql.DB
	keys *crypto.KeyRing
}

func New(db *sql.DB, keys *crypto.KeyRing) *Store {
	if db == nil || keys == nil {
		return nil
	}
	return &Store{db: db, keys: keys}
}

func OrderReference(receipt, orderID string) string {
	return digest(receipt, "retired-payment-order-v1", orderID)
}

type match struct {
	receipt, order, currency string
	amount, purgeAfter       int64
	paid                     bool
}

// Save runs in the same transaction as the financial snapshot before tenant
// deletion. An archived reference can never be reassigned to a different order.
func (s *Store) Save(ctx context.Context, tx *sql.Tx, snapshot Snapshot) error {
	if s == nil {
		return nil
	}
	current := match{receipt: snapshot.Receipt, order: snapshot.OrderRef, currency: currency(snapshot.Currency),
		amount: snapshot.AmountMicros, paid: snapshot.WasPaid}
	if current.amount <= 0 || current.currency == "" || current.receipt == "" || current.order == "" {
		return ErrMismatch
	}
	for _, ref := range snapshot.References {
		hashes := s.refHashes(snapshot.Provider, ref)
		if len(hashes) != 0 {
			if err := bind(ctx, tx, snapshot.Provider, hashes[0], current); err != nil {
				return err
			}
		}
	}
	return nil
}

// Record is only called after provider authentication and an absent live order.
// It acknowledges an exact archived match without recreating any tenant data.
func (s *Store) Record(ctx context.Context, event Event, now time.Time) (bool, error) {
	if s == nil || !validEvent(event) {
		return false, nil
	}
	hashes := make([][sha256.Size]byte, 0, len(event.References))
	groups := make([][][sha256.Size]byte, 0, len(event.References))
	for _, ref := range event.References {
		if variants := s.refHashes(event.Provider, ref); len(variants) != 0 {
			groups = append(groups, variants)
			hashes = append(hashes, variants...)
		}
	}
	if len(hashes) == 0 {
		return false, nil
	}
	slices.SortFunc(hashes, func(a, b [sha256.Size]byte) int { return bytes.Compare(a[:], b[:]) })
	hashes = slices.Compact(hashes)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	scope, found, err := lookup(ctx, tx, event.Provider, hashes, now.Unix())
	if err != nil || len(found) == 0 {
		return false, err
	}
	if currency(event.Currency) != scope.currency || event.AmountMicros > scope.amount ||
		event.Kind == "paid" && event.AmountMicros != scope.amount {
		return false, ErrMismatch
	}
	// A trusted callback can supply an intent or charge ID that did not exist
	// when the order was archived. Bind it to the same receipt for later events.
	for _, variants := range groups {
		if !slices.ContainsFunc(variants, func(hash [sha256.Size]byte) bool { return found[hash] }) {
			if err := bind(ctx, tx, event.Provider, variants[0], scope); err != nil {
				return false, err
			}
		}
	}
	if event.Kind != "paid" || !scope.paid {
		eventID := event.EventID
		if event.Kind == "paid" {
			// Payment completion is singular for a verified order, even if
			// the provider delivers it under several notification types.
			eventID = ""
		}
		ref := digest(scope.receipt, scope.order, "late-provider-event-v1", event.Kind, eventID)
		if _, err := tx.ExecContext(ctx, `INSERT INTO erased_financial_records
			(receipt,category,record_ref,event_time,event_type,amount_micros,balance_micros,currency,provider,purge_after)
			VALUES (?,'late_provider_event',?,?,?,?,0,?,?,?) ON DUPLICATE KEY UPDATE record_ref=record_ref`,
			scope.receipt, ref, now.UTC().Format(time.RFC3339), event.Kind, event.AmountMicros,
			scope.currency, event.Provider, scope.purgeAfter); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

func lookup(ctx context.Context, tx *sql.Tx, provider string, hashes [][sha256.Size]byte, now int64) (match, map[[sha256.Size]byte]bool, error) {
	args := make([]any, 0, len(hashes)+2)
	args = append(args, provider, now)
	for _, hash := range hashes {
		args = append(args, hash[:])
	}
	in := strings.TrimSuffix(strings.Repeat("?,", len(hashes)), ",")
	rows, err := tx.QueryContext(ctx, `SELECT reference_hash,receipt,order_ref,currency,amount_micros,was_paid,purge_after
		FROM retired_payment_refs WHERE provider=? AND (purge_after=0 OR purge_after>?) AND reference_hash IN (`+in+`)
		ORDER BY reference_hash FOR UPDATE`, args...)
	if err != nil {
		return match{}, nil, err
	}
	defer rows.Close()
	var scope match
	found := make(map[[sha256.Size]byte]bool)
	for rows.Next() {
		var row match
		var raw []byte
		if err := rows.Scan(&raw, &row.receipt, &row.order, &row.currency, &row.amount, &row.paid, &row.purgeAfter); err != nil {
			return match{}, nil, err
		}
		if len(raw) != sha256.Size || len(found) != 0 && scope != row {
			return match{}, nil, ErrMismatch
		}
		found[[sha256.Size]byte(raw)] = true
		scope = row
	}
	return scope, found, rows.Err()
}

func bind(ctx context.Context, tx *sql.Tx, provider string, hash [sha256.Size]byte, expected match) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO retired_payment_refs
		(provider,reference_hash,receipt,order_ref,currency,amount_micros,was_paid,purge_after)
		VALUES (?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE reference_hash=reference_hash`,
		provider, hash[:], expected.receipt, expected.order, expected.currency, expected.amount, expected.paid, expected.purgeAfter)
	if err != nil {
		return err
	}
	var actual match
	err = tx.QueryRowContext(ctx, `SELECT receipt,order_ref,currency,amount_micros,was_paid,purge_after
		FROM retired_payment_refs WHERE provider=? AND reference_hash=? FOR UPDATE`, provider, hash[:]).
		Scan(&actual.receipt, &actual.order, &actual.currency, &actual.amount, &actual.paid, &actual.purgeAfter)
	if err != nil {
		return err
	}
	if actual != expected {
		return ErrMismatch
	}
	return nil
}

func (s *Store) refHashes(provider string, ref Reference) [][sha256.Size]byte {
	if !validIdentifier(ref.ID) || !validReference(provider, ref) {
		return nil
	}
	return s.keys.DomainMACs("retired-payment-reference", []byte(strings.Join(
		[]string{provider, ref.Kind, strconv.FormatInt(ref.BotID, 10), ref.ID}, "\x00")))
}

func validReference(provider string, ref Reference) bool {
	switch provider {
	case "stripe":
		return ref.BotID == 0 && (ref.Kind == "session" || ref.Kind == "intent" || ref.Kind == "charge" || ref.Kind == "relay_order")
	case "paddle":
		return ref.BotID == 0 && ref.Kind == "transaction"
	case "telegram_stars":
		return ref.BotID > 0 && (ref.Kind == "invoice" || ref.Kind == "charge")
	}
	return false
}

func validEvent(event Event) bool {
	switch event.Kind {
	case "paid", "refund", "dispute", "dispute_reversal":
		return validIdentifier(event.EventID) && event.AmountMicros > 0 && currency(event.Currency) != ""
	}
	return false
}

func validIdentifier(s string) bool {
	return s != "" && len(s) <= 512 && !strings.ContainsRune(s, 0) && strings.TrimSpace(s) == s
}

func currency(value string) string {
	value = strings.ToUpper(strings.TrimSpace(value))
	if len(value) != 3 || strings.Trim(value, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		return ""
	}
	return value
}

func digest(values ...string) string {
	h := sha256.Sum256([]byte(strings.Join(values, "\x00")))
	return hex.EncodeToString(h[:])
}
