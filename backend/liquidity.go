package main

import (
	"context"
	"database/sql"
	"time"
)

const liquidityInterval = 5 * time.Second

// Retire old standing quotes (including configured override accounts). No bot
// orders should remain available to match a newly submitted user order.
func retireBotQuotes(ctx context.Context, db *sql.DB, botID int64) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(3031)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE orders SET cancelled = true
  WHERE user_id = $1 AND remaining > 0 AND NOT cancelled`, botID); err != nil {
		return err
	}
	return tx.Commit()
}
