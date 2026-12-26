package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// dismissedKeyPrefix keys each user's dismissed bell notices in the config
// table, so they follow the user from browser to browser.
const dismissedKeyPrefix = "notices:dismissed:"

// GetDismissedNotices returns what actor put away in the bell, without the
// entries whose time has passed.
func (s *Store) GetDismissedNotices(ctx context.Context, actor string) ([]domain.DismissedNotice, error) {
	if strings.TrimSpace(actor) == "" {
		return nil, errors.New("dismissed notices need a user")
	}
	var raw string
	err := s.reader(ctx).QueryRowContext(ctx, `SELECT value_json FROM config WHERE key = ?`, dismissedKeyPrefix+actor).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []domain.DismissedNotice{}, nil
	}
	if err != nil {
		return nil, err
	}
	var list []domain.DismissedNotice
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		// A row nobody can read is no reason to break the bell.
		return []domain.DismissedNotice{}, nil
	}
	out, err := domain.CleanDismissedNotices(list, time.Now())
	if err != nil {
		return []domain.DismissedNotice{}, nil
	}
	return out, nil
}

// SetDismissedNotices replaces what actor put away in the bell and returns
// the list as stored.
func (s *Store) SetDismissedNotices(ctx context.Context, actor string, list []domain.DismissedNotice) ([]domain.DismissedNotice, error) {
	if strings.TrimSpace(actor) == "" {
		return nil, errors.New("dismissed notices need a user")
	}
	out, err := domain.CleanDismissedNotices(list, time.Now())
	if err != nil {
		return nil, err
	}
	key := dismissedKeyPrefix + actor
	if len(out) == 0 {
		_, err = s.db.ExecContext(ctx, `DELETE FROM config WHERE key = ?`, key)
		return out, err
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO config(key, value_json, revision, updated_at) VALUES(?, ?, 1, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, revision=revision+1, updated_at=excluded.updated_at`,
		key, string(encoded), nowUTC())
	return out, err
}
