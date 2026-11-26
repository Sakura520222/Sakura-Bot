package wikispaces

import (
	"context"
	"database/sql"
	"errors"
)

// WorkflowEvidenceCurrent checks the original grant, revision and protection
// epoch without returning private message content to the workflow worker.
func WorkflowEvidenceCurrent(ctx context.Context, tx *sql.Tx, tid, cid, space string, proof Evidence) (bool, error) {
	var one int
	e := tx.QueryRowContext(ctx, "SELECT 1"+witnessFrom+witnessKey+` AND g.asset_id=? AND s.telegram_message_id=? AND s.revision=? AND g.version=? AND COALESCE(ep.epoch,0)=? FOR SHARE`, tid, cid, space, proof.AssetID, proof.MessageID, proof.Revision, proof.GrantVersion, proof.SourceEpoch).Scan(&one)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	return e == nil, e
}
