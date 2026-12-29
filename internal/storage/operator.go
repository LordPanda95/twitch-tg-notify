package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

// RecordProfileError implements domain.ErrorRecorder.
func (s *Store) RecordProfileError(ctx context.Context, profileID int64, event string) error {
	_, err := execRows(ctx, s.write, "INSERT INTO profile_errors (profile_id, event, created_at) VALUES (?, ?, ?)",
		profileID, event, ts(s.now()))
	if err != nil {
		return fmt.Errorf("record profile error: %w", err)
	}
	return nil
}

// Stats implements domain.OperatorStore.
func (s *Store) Stats(ctx context.Context, errorsSince time.Time) (domain.Stats, error) {
	var st domain.Stats
	err := s.read.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM profiles),
		(SELECT count(*) FROM profiles WHERE enabled = 1 AND blocked = 0),
		(SELECT count(*) FROM profiles WHERE blocked = 1),
		(SELECT count(*) FROM stream_state s JOIN profiles p ON p.id = s.profile_id
			WHERE s.is_live = 1 AND p.enabled = 1 AND p.blocked = 0),
		(SELECT count(*) FROM donatty_connections WHERE status <> ?),
		(SELECT count(*) FROM profile_errors WHERE created_at >= ?)`,
		domain.DonattyReconnectRequired, ts(errorsSince)).
		Scan(&st.Profiles, &st.Enabled, &st.Blocked, &st.Live, &st.DonattyConnected, &st.Errors)
	if err != nil {
		return domain.Stats{}, fmt.Errorf("get stats: %w", err)
	}
	return st, nil
}

// The filter is an argument, so the query text never depends on input.
const findProfiles = ` FROM profiles p LEFT JOIN stream_state s ON s.profile_id = p.id
	WHERE (?1 = 'all'
		OR (?1 = 'live' AND s.is_live = 1 AND p.enabled = 1 AND p.blocked = 0)
		OR (?1 = 'blocked' AND p.blocked = 1)
		OR (?1 = 'errors' AND EXISTS (SELECT 1 FROM profile_errors e WHERE e.profile_id = p.id AND e.created_at >= ?2)))
	AND (?3 = '' OR instr(p.twitch_login, ?3) > 0)`

// FindProfiles implements domain.OperatorStore.
func (s *Store) FindProfiles(ctx context.Context, q domain.ProfileQuery) ([]domain.ProfileStatus, int, error) {
	if q.Filter == "" {
		q.Filter = domain.FilterAll
	}
	args := []any{string(q.Filter), ts(q.ErrorsSince), strings.ToLower(strings.TrimSpace(q.Search))}
	var total int
	if err := s.read.QueryRowContext(ctx, "SELECT count(*)"+findProfiles, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count found profiles: %w", err)
	}
	page, err := s.statuses(ctx, "SELECT "+profileColumns+", "+stateColumns+findProfiles+" ORDER BY p.id LIMIT ?4 OFFSET ?5",
		append(args, q.Limit, q.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	return page, total, nil
}

// LastProfileError implements domain.OperatorStore.
func (s *Store) LastProfileError(ctx context.Context, profileID int64) (domain.ProfileError, error) {
	e := domain.ProfileError{ProfileID: profileID}
	var created sql.NullTime
	err := s.read.QueryRowContext(ctx, `SELECT id, event, created_at FROM profile_errors WHERE profile_id = ?
		ORDER BY id DESC LIMIT 1`, profileID).Scan(&e.ID, &e.Event, &created)
	if err != nil {
		return domain.ProfileError{}, fmt.Errorf("get last profile error: %w", notFound(err))
	}
	e.CreatedAt = utc(created)
	return e, nil
}

// RecentErrors implements domain.OperatorStore, the newest come first.
func (s *Store) RecentErrors(ctx context.Context, since time.Time, limit int) (_ []domain.ProfileError, err error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id, profile_id, event, created_at FROM profile_errors
		WHERE created_at >= ? ORDER BY id DESC LIMIT ?`, ts(since), limit)
	if err != nil {
		return nil, fmt.Errorf("list errors: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var out []domain.ProfileError
	for rows.Next() {
		var e domain.ProfileError
		var created sql.NullTime
		if err := rows.Scan(&e.ID, &e.ProfileID, &e.Event, &created); err != nil {
			return nil, fmt.Errorf("scan error record: %w", err)
		}
		e.CreatedAt = utc(created)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list errors: %w", err)
	}
	return out, nil
}

// DeleteOldErrors implements domain.OperatorStore.
func (s *Store) DeleteOldErrors(ctx context.Context, before time.Time) error {
	if _, err := execRows(ctx, s.write, "DELETE FROM profile_errors WHERE created_at < ?", ts(before)); err != nil {
		return fmt.Errorf("delete old errors: %w", err)
	}
	return nil
}

// LogOperatorAction implements domain.OperatorStore. CreatedAt is set by the storage.
func (s *Store) LogOperatorAction(ctx context.Context, a domain.OperatorAction) error {
	_, err := execRows(ctx, s.write, "INSERT INTO operator_log (action, profile_id, details, created_at) VALUES (?, ?, ?, ?)",
		a.Action, intNull(a.ProfileID), a.Details, ts(s.now()))
	if err != nil {
		return fmt.Errorf("log operator action: %w", err)
	}
	return nil
}

// AppState implements domain.OperatorStore.
func (s *Store) AppState(ctx context.Context, key string) (string, error) {
	var v string
	err := s.read.QueryRowContext(ctx, "SELECT value FROM app_state WHERE key = ?", key).Scan(&v)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("get app state: %w", err)
	}
	return v, nil
}

// SetAppState implements domain.OperatorStore.
func (s *Store) SetAppState(ctx context.Context, key, value string) error {
	_, err := execRows(ctx, s.write, `INSERT INTO app_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("set app state: %w", err)
	}
	return nil
}
