// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package wikispaces

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"slices"
	"time"
)

// CheckNextDomain claims one previously verified domain. DNS runs after the
// claim commits, keeping the connection pool available during slow responses.
func (s *Store) CheckNextDomain(ctx context.Context, lookup func(context.Context, string) ([]string, error)) (bool, error) {
	tx, e := s.db.Raw().BeginTx(ctx, nil)
	if e != nil {
		return false, e
	}
	defer tx.Rollback()
	var id, tid, host, proof string
	e = tx.QueryRowContext(ctx, `SELECT id,tenant_id,hostname,proof FROM wiki_space_domains WHERE check_after<=UNIX_TIMESTAMP() ORDER BY check_after LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id, &tid, &host, &proof)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if _, e = tx.ExecContext(ctx, `UPDATE wiki_space_domains SET check_after=UNIX_TIMESTAMP()+3600 WHERE tenant_id=? AND id=?`, tid, id); e != nil {
		return false, e
	}
	if e = tx.Commit(); e != nil {
		return false, e
	}
	bounded, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	records, e := lookup(bounded, "_sakura-wiki."+host+".")
	var dns *net.DNSError
	if e != nil && !(errors.As(e, &dns) && dns.IsNotFound) {
		return true, e
	}
	if slices.Contains(records, "sakura-wiki="+proof) {
		_, e = s.db.Raw().ExecContext(ctx, `UPDATE wiki_space_domains SET verified_at=UNIX_TIMESTAMP(),check_after=UNIX_TIMESTAMP()+86400 WHERE tenant_id=? AND id=? AND proof=?`, tid, id, proof)
	} else {
		_, e = s.db.Raw().ExecContext(ctx, `DELETE FROM wiki_space_domains WHERE tenant_id=? AND id=? AND proof=?`, tid, id, proof)
	}
	return true, e
}
