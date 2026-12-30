package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// This fork's own table, so it has no migration number. It holds one row at most.
const dashboardPasswordSchema = `CREATE TABLE IF NOT EXISTS dashboard_password (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    hash TEXT NOT NULL,
    updated_at TEXT NOT NULL
);`

// DashboardPasswordHash returns ErrNotFound until a password has been set.
func (d *DB) DashboardPasswordHash(ctx context.Context) (string, error) {
	var hash string
	err := d.db.QueryRowContext(ctx, `SELECT hash FROM dashboard_password WHERE id=1`).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return hash, err
}

// ReplaceDashboardPassword stores a new hash, or removes the password when
// hash is empty, and signs out every browser in the same transaction. Phones
// using the native app keep their own sessions.
func (d *DB) ReplaceDashboardPassword(ctx context.Context, hash string, at time.Time) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if hash == "" {
		_, err = tx.ExecContext(ctx, `DELETE FROM dashboard_password`)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO dashboard_password(id,hash,updated_at) VALUES(1,?,?)
ON CONFLICT(id) DO UPDATE SET hash=excluded.hash,updated_at=excluded.updated_at`, hash, formatTime(at))
	}
	if err != nil {
		return fmt.Errorf("save dashboard password: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE device_sessions SET revoked_at=? WHERE kind='browser' AND revoked_at IS NULL`, formatTime(at)); err != nil {
		return fmt.Errorf("sign out browsers: %w", err)
	}
	return tx.Commit()
}
