// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
)

const starsHistoryPageSize = 100

type starsHistoryPartner struct {
	Type            string
	TransactionType string `json:"transaction_type"`
	User            struct{ ID int64 }
	InvoicePayload  string `json:"invoice_payload"`
	Subscription    int64  `json:"subscription_period"`
}

type starsHistoryEntry struct {
	ID               string
	Amount, Date     int64
	Nanostars        int64 `json:"nanostar_amount"`
	Source, Receiver *starsHistoryPartner
}

func (e starsHistoryEntry) key() string {
	d := sha256.Sum256([]byte(fmt.Sprintf("%t\x00%t\x00%s\x00%d\x00%d\x00%d", e.Source != nil, e.Receiver != nil, e.ID, e.Date, e.Amount, e.Nanostars)))
	return hex.EncodeToString(d[:])
}

type starsHistoryCursor struct {
	complete, head, overlap string
	offset                  int
}

func (c *starsHistoryCursor) reset() { c.head, c.overlap, c.offset = "", "", 0 }

func (c *starsHistoryCursor) finish() {
	c.complete = c.head
	c.reset()
}

func (r *PaymentRouter) reconcileStarsHistory(ctx context.Context, p *StarsCheckout) error {
	s := r.billing
	//nolint:tenantsql // A provider-level worker discovers whether this configured Bot has any approved orders.
	err := s.platform.Raw().QueryRowContext(ctx, `SELECT 1 FROM billing_stars_checkouts WHERE bot_id=? AND query_id<>'' LIMIT 1`, p.botID).Scan(new(int))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	insert := `INSERT INTO billing_stars_history_cursors(bot_id) VALUES(?)`
	if s.dialect == database.DialectMySQL {
		insert += " ON DUPLICATE KEY UPDATE bot_id=bot_id"
	} else {
		insert += " ON CONFLICT(bot_id) DO NOTHING"
	}
	if _, err = s.platform.Raw().ExecContext(ctx, insert, p.botID); err != nil {
		return err
	}
	lease := database.NewUUIDv7Hex()
	now := s.nowFn().Unix()
	claim, err := s.platform.Raw().ExecContext(ctx, `UPDATE billing_stars_history_cursors SET lease_id=?,next_at=?,
		completed_head=CASE WHEN retry_requested THEN '' ELSE completed_head END,
		scan_head=CASE WHEN retry_requested THEN '' ELSE scan_head END,
		overlap_key=CASE WHEN retry_requested THEN '' ELSE overlap_key END,
		next_offset=CASE WHEN retry_requested THEN 0 ELSE next_offset END,retry_requested=FALSE
		WHERE bot_id=? AND next_at<=?`, lease, now+90, p.botID, now)
	if err != nil {
		return err
	}
	if n, e := claim.RowsAffected(); e != nil || n == 0 {
		return e
	}
	var cursor starsHistoryCursor
	if err := s.platform.Raw().QueryRowContext(ctx, `SELECT completed_head,scan_head,overlap_key,next_offset
		FROM billing_stars_history_cursors WHERE bot_id=? AND lease_id=?`, p.botID, lease).
		Scan(&cursor.complete, &cursor.head, &cursor.overlap, &cursor.offset); err != nil {
		return err
	}
	before := cursor
	work, cancel := context.WithTimeout(ctx, 30*time.Second)
	finished, workErr := r.reconcileStarsPage(work, p, &cursor)
	cancel()
	var nextAt int64
	if workErr != nil {
		cursor = before
		nextAt = s.nowFn().Add(30 * time.Second).Unix()
	} else if finished {
		nextAt = s.nowFn().Add(time.Minute).Unix()
	}
	save, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	_, err = s.platform.Raw().ExecContext(save, `UPDATE billing_stars_history_cursors SET
		completed_head=?,scan_head=?,overlap_key=?,next_offset=?,lease_id='',
		next_at=CASE WHEN retry_requested THEN 0 ELSE ? END WHERE bot_id=? AND lease_id=?`,
		cursor.complete, cursor.head, cursor.overlap, cursor.offset, nextAt, p.botID, lease)
	return errors.Join(workErr, err)
}

func (r *PaymentRouter) reconcileStarsPage(ctx context.Context, p *StarsCheckout, c *starsHistoryCursor) (bool, error) {
	if c.offset < 0 || c.offset > math.MaxInt32-starsHistoryPageSize {
		return false, errors.New("Stars 账单分页位置无效")
	}
	var page struct{ Transactions []starsHistoryEntry }
	if err := p.api.CallMethodOnce(ctx, p.token, "getStarTransactions",
		map[string]int{"offset": c.offset, "limit": starsHistoryPageSize}, &page); err != nil {
		return false, err
	}
	if len(page.Transactions) > starsHistoryPageSize {
		return false, errors.New("Stars 账单页超出请求范围")
	}
	overlap := -1
	keys := make([]string, len(page.Transactions))
	for i, row := range page.Transactions {
		if row.ID == "" || row.Date <= 0 || i > 0 && row.Date > page.Transactions[i-1].Date {
			return false, errors.New("Stars 账单返回了无效的交易顺序")
		}
		keys[i] = row.key()
		if c.overlap != "" && keys[i] == c.overlap {
			overlap = i
		}
	}
	if c.overlap != "" && overlap < 0 {
		// New activity can shift an offset. Start from the head again and
		// retain the last complete checkpoint instead of skipping a gap.
		c.reset()
		return false, nil
	}
	if len(keys) == 0 || overlap == 0 && len(keys) == 1 {
		c.finish()
		return true, nil
	}
	if c.head == "" {
		c.head = keys[0]
	}
	end := len(keys)
	for i := overlap + 1; i < end; i++ {
		if keys[i] == c.complete {
			end = i
			break
		}
	}
	// Apply reversals first so recovering a missing sale does not grant an
	// already-refunded term, even when both records share a single page.
	for _, refund := range []bool{true, false} {
		for _, e := range page.Transactions[overlap+1 : end] {
			if (e.Receiver != nil) == refund {
				if err := r.reconcileStarsEntry(ctx, p.botID, e); err != nil {
					return false, err
				}
			}
		}
	}
	if end < len(keys) {
		c.finish()
		return true, nil
	}
	c.offset += len(keys) - 1
	c.overlap = keys[len(keys)-1]
	return false, nil
}
