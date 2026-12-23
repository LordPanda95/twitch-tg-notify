package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

// SaveUser implements domain.MemberStore.
func (s *Store) SaveUser(ctx context.Context, telegramID int64, name string) error {
	_, err := execRows(ctx, s.write, `INSERT INTO users (telegram_id, name, reachable) VALUES (?, ?, 1)
		ON CONFLICT (telegram_id) DO UPDATE SET name = excluded.name, reachable = 1`, telegramID, name)
	if err != nil {
		return fmt.Errorf("save user: %w", err)
	}
	return nil
}

// User implements domain.MemberStore.
func (s *Store) User(ctx context.Context, telegramID int64) (domain.User, error) {
	u := domain.User{TelegramID: telegramID}
	err := s.read.QueryRowContext(ctx, "SELECT name, reachable FROM users WHERE telegram_id = ?", telegramID).Scan(&u.Name, &u.Reachable)
	if err != nil {
		return domain.User{}, fmt.Errorf("get user: %w", notFound(err))
	}
	return u, nil
}

// SetReachable implements domain.MemberStore.
func (s *Store) SetReachable(ctx context.Context, telegramID int64, reachable bool) error {
	if err := execOne(ctx, s.write, "UPDATE users SET reachable = ? WHERE telegram_id = ?", reachable, telegramID); err != nil {
		return fmt.Errorf("set user reachable: %w", err)
	}
	return nil
}

// Role implements domain.MemberStore.
func (s *Store) Role(ctx context.Context, profileID, telegramID int64) (domain.Role, error) {
	var role domain.Role
	err := s.read.QueryRowContext(ctx, "SELECT role FROM profile_admins WHERE profile_id = ? AND telegram_id = ?",
		profileID, telegramID).Scan(&role)
	if err != nil {
		return "", fmt.Errorf("get role: %w", notFound(err))
	}
	return role, nil
}

// Members implements domain.MemberStore, the owner comes first.
func (s *Store) Members(ctx context.Context, profileID int64) (_ []domain.Member, err error) {
	rows, err := s.read.QueryContext(ctx, `SELECT u.telegram_id, u.name, u.reachable, a.role, a.added_at
		FROM profile_admins a JOIN users u ON u.telegram_id = a.telegram_id
		WHERE a.profile_id = ? ORDER BY a.role DESC, a.added_at, a.telegram_id`, profileID)
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var out []domain.Member
	for rows.Next() {
		var m domain.Member
		var added sql.NullTime
		if err := rows.Scan(&m.TelegramID, &m.Name, &m.Reachable, &m.Role, &added); err != nil {
			return nil, fmt.Errorf("scan member: %w", err)
		}
		m.AddedAt = utc(added)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	return out, nil
}

// RemoveAdmin implements domain.MemberStore.
func (s *Store) RemoveAdmin(ctx context.Context, profileID, telegramID int64) error {
	err := execOne(ctx, s.write, "DELETE FROM profile_admins WHERE profile_id = ? AND telegram_id = ? AND role = ?",
		profileID, telegramID, domain.RoleAdmin)
	if err != nil {
		return fmt.Errorf("remove admin: %w", err)
	}
	return nil
}

// TransferOwnership implements domain.MemberStore.
func (s *Store) TransferOwnership(ctx context.Context, profileID, fromID, toID int64, maxPerUser int) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		owned, err := countOwned(ctx, tx, toID)
		if err != nil {
			return err
		}
		if owned >= maxPerUser {
			return domain.ErrUserProfileLimit
		}
		const setRole = "UPDATE profile_admins SET role = ? WHERE profile_id = ? AND telegram_id = ? AND role = ?"
		if err := execOne(ctx, tx, setRole, domain.RoleAdmin, profileID, fromID, domain.RoleOwner); err != nil {
			return err
		}
		if err := execOne(ctx, tx, setRole, domain.RoleOwner, profileID, toID, domain.RoleAdmin); err != nil {
			return err
		}
		if _, err := execRows(ctx, tx, "DELETE FROM invites WHERE profile_id = ?", profileID); err != nil {
			return err
		}
		_, err = execRows(ctx, tx, "DELETE FROM oauth_states WHERE profile_id = ?", profileID)
		return err
	})
	if err != nil {
		return fmt.Errorf("transfer ownership: %w", err)
	}
	return nil
}

// CreateInvite implements domain.MemberStore.
func (s *Store) CreateInvite(ctx context.Context, profileID int64, codeHash string, expiresAt time.Time) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := execRows(ctx, tx, "DELETE FROM invites WHERE expires_at <= ?", ts(s.now())); err != nil {
			return err
		}
		_, err := execRows(ctx, tx, "INSERT INTO invites (code_hash, profile_id, expires_at) VALUES (?, ?, ?)",
			codeHash, profileID, ts(expiresAt))
		return err
	})
	if err != nil {
		return fmt.Errorf("create invite: %w", err)
	}
	return nil
}

// AcceptInvite implements domain.MemberStore.
func (s *Store) AcceptInvite(ctx context.Context, codeHash string, telegramID int64) (int64, error) {
	var profileID int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var expires sql.NullTime
		err := tx.QueryRowContext(ctx, "SELECT profile_id, expires_at FROM invites WHERE code_hash = ?", codeHash).Scan(&profileID, &expires)
		if err != nil {
			return notFound(err)
		}
		now := s.now()
		if !now.Before(utc(expires)) {
			return domain.ErrExpired
		}
		added, err := execRows(ctx, tx, `INSERT INTO profile_admins (profile_id, telegram_id, role, added_at)
			VALUES (?, ?, ?, ?) ON CONFLICT (profile_id, telegram_id) DO NOTHING`, profileID, telegramID, domain.RoleAdmin, ts(now))
		if err != nil {
			return err
		}
		if added == 0 {
			return domain.ErrAlreadyMember
		}
		return execOne(ctx, tx, "DELETE FROM invites WHERE code_hash = ? AND profile_id = ?", codeHash, profileID)
	})
	if err != nil {
		return profileID, fmt.Errorf("accept invite: %w", err)
	}
	return profileID, nil
}

// ReachableOwners implements domain.MemberStore.
func (s *Store) ReachableOwners(ctx context.Context) ([]int64, error) {
	return s.ids(ctx, `SELECT DISTINCT u.telegram_id FROM users u JOIN profile_admins a ON a.telegram_id = u.telegram_id
		WHERE a.role = ? AND u.reachable = 1 ORDER BY u.telegram_id`, domain.RoleOwner)
}
