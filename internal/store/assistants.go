package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// This fork's own tables. Assistant keys deliberately do not live in
// device_sessions: a build without this feature would treat them as paired
// devices there and give them full job control. In a separate table such a
// build does not know them, so they stop working instead.
const assistantSchema = `CREATE TABLE IF NOT EXISTS assistant_keys (
    id TEXT PRIMARY KEY,
    token_hash TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    profiles_json TEXT NOT NULL DEFAULT '[]',
    issuer TEXT NOT NULL,
    created_at TEXT NOT NULL,
    last_used_at TEXT,
    revoked_at TEXT
);
CREATE TABLE IF NOT EXISTS assistant_drafts (
    task_id TEXT PRIMARY KEY,
    assistant_id TEXT NOT NULL REFERENCES assistant_keys(id),
    created_at TEXT NOT NULL
);`

// ErrDraftLimit means an assistant has used up its drafts for the day.
var ErrDraftLimit = errors.New("assistant draft limit reached")

// Assistant is a limited key. It never carries the credential or its hash.
type Assistant struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Profiles   []string   `json:"profiles"` // the only execution profiles its drafts may use
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

func (d *DB) CreateAssistant(ctx context.Context, item Assistant, tokenHash, issuer string) error {
	profiles, err := json.Marshal(item.Profiles)
	if err != nil {
		return fmt.Errorf("encode assistant profiles: %w", err)
	}
	_, err = d.db.ExecContext(ctx, `INSERT INTO assistant_keys(id,token_hash,name,profiles_json,issuer,created_at) VALUES(?,?,?,?,?,?)`,
		item.ID, tokenHash, item.Name, string(profiles), issuer, formatTime(item.CreatedAt))
	return err
}

// AuthenticateAssistant accepts only unrevoked keys issued under the current
// owner key (issuer), so rotating that key also ends every assistant key.
func (d *DB) AuthenticateAssistant(ctx context.Context, tokenHash, issuer string, at time.Time) (Assistant, error) {
	item, err := scanAssistant(d.db.QueryRowContext(ctx, `SELECT id,name,profiles_json,created_at,last_used_at,revoked_at FROM assistant_keys
WHERE token_hash=? AND issuer=? AND revoked_at IS NULL`, tokenHash, issuer))
	if errors.Is(err, sql.ErrNoRows) {
		return Assistant{}, ErrNotFound
	}
	if err != nil {
		return Assistant{}, err
	}
	_, err = d.db.ExecContext(ctx, `UPDATE assistant_keys SET last_used_at=? WHERE id=? AND (last_used_at IS NULL OR last_used_at<=?)`,
		formatTime(at), item.ID, formatTime(at.Add(-time.Minute)))
	return item, err
}

func (d *DB) Assistants(ctx context.Context) ([]Assistant, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id,name,profiles_json,created_at,last_used_at,revoked_at FROM assistant_keys ORDER BY created_at,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Assistant{}
	for rows.Next() {
		item, err := scanAssistant(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (d *DB) RevokeAssistant(ctx context.Context, id string, at time.Time) error {
	result, err := d.db.ExecContext(ctx, `UPDATE assistant_keys SET revoked_at=COALESCE(revoked_at,?) WHERE id=?`, formatTime(at), id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// ReserveAssistantDraft records a draft before it is created, refusing more
// than limit since the given time. One statement keeps parallel requests from
// passing the limit together. Deleting the job does not give the slot back.
func (d *DB) ReserveAssistantDraft(ctx context.Context, assistantID, taskID string, at, since time.Time, limit int) error {
	result, err := d.db.ExecContext(ctx, `INSERT INTO assistant_drafts(task_id,assistant_id,created_at)
SELECT ?,?,? WHERE (SELECT COUNT(*) FROM assistant_drafts WHERE assistant_id=? AND created_at>?) < ?`,
		taskID, assistantID, formatTime(at), assistantID, formatTime(since), limit)
	if err != nil {
		return fmt.Errorf("reserve assistant draft: %w", err)
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return ErrDraftLimit
	}
	return err
}

func scanAssistant(row scanner) (Assistant, error) {
	var item Assistant
	var profiles, created string
	var used, revoked sql.NullString
	if err := row.Scan(&item.ID, &item.Name, &profiles, &created, &used, &revoked); err != nil {
		return Assistant{}, err
	}
	if err := json.Unmarshal([]byte(profiles), &item.Profiles); err != nil {
		return Assistant{}, fmt.Errorf("decode assistant profiles: %w", err)
	}
	var err error
	if item.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
		return Assistant{}, err
	}
	for _, field := range []struct {
		value  sql.NullString
		target **time.Time
	}{{used, &item.LastUsedAt}, {revoked, &item.RevokedAt}} {
		if field.value.Valid {
			at, err := time.Parse(time.RFC3339Nano, field.value.String)
			if err != nil {
				return Assistant{}, err
			}
			*field.target = &at
		}
	}
	return item, nil
}
