package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const profileColumns = `p.id, p.setup_step, p.enabled, p.blocked, p.twitch_user_id, p.twitch_login,
	p.telegram_channel_id, p.telegram_channel_title, p.channel_ok, p.donate_url, p.donate_url_manual,
	p.goal_enabled, p.post_template, p.custom_image_file_id, p.created_at, p.updated_at`

// profileRow receives profileColumns.
type profileRow struct {
	p                                          domain.Profile
	twitchID, login, title, donate, customFile sql.NullString
	channel                                    sql.NullInt64
	created, updated                           sql.NullTime
}

func (r *profileRow) dest() []any {
	return []any{
		&r.p.ID, &r.p.SetupStep, &r.p.Enabled, &r.p.Blocked, &r.twitchID, &r.login, &r.channel, &r.title,
		&r.p.ChannelOK, &r.donate, &r.p.DonateURLManual, &r.p.GoalEnabled, &r.p.PostTemplate, &r.customFile,
		&r.created, &r.updated,
	}
}

func (r *profileRow) profile() domain.Profile {
	p := r.p
	p.TwitchUserID, p.TwitchLogin = r.twitchID.String, r.login.String
	p.TelegramChannelID, p.TelegramChannelTitle = r.channel.Int64, r.title.String
	p.DonateURL, p.CustomImageFileID = r.donate.String, r.customFile.String
	p.CreatedAt, p.UpdatedAt = utc(r.created), utc(r.updated)
	return p
}

// CreateProfile implements domain.ProfileStore.
func (s *Store) CreateProfile(ctx context.Context, ownerID int64, limits domain.ProfileLimits) (domain.Profile, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var closed string
		err := tx.QueryRowContext(ctx, "SELECT value FROM app_state WHERE key = ?", domain.StateRegistrationClosed).Scan(&closed)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read registration state: %w", err)
		}
		if closed != "" {
			return domain.ErrRegistrationClosed
		}
		var total, owned int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM profiles").Scan(&total); err != nil {
			return fmt.Errorf("count profiles: %w", err)
		}
		if owned, err = countOwned(ctx, tx, ownerID); err != nil {
			return err
		}
		if owned >= limits.PerUser {
			return domain.ErrUserProfileLimit
		}
		if total >= limits.Total {
			return domain.ErrProfileLimit
		}
		now := ts(s.now())
		res, err := tx.ExecContext(ctx,
			"INSERT INTO profiles (setup_step, post_template, created_at, updated_at) VALUES (?, ?, ?, ?)",
			domain.StepTwitch, domain.DefaultPostTemplate, now, now)
		if err != nil {
			return fmt.Errorf("insert profile: %w", err)
		}
		if id, err = res.LastInsertId(); err != nil {
			return fmt.Errorf("read profile id: %w", err)
		}
		_, err = execRows(ctx, tx,
			"INSERT INTO profile_admins (profile_id, telegram_id, role, added_at) VALUES (?, ?, ?, ?)",
			id, ownerID, domain.RoleOwner, now)
		return err
	})
	if err != nil {
		return domain.Profile{}, fmt.Errorf("create profile: %w", err)
	}
	return s.Profile(ctx, id)
}

func countOwned(ctx context.Context, tx *sql.Tx, telegramID int64) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx,
		"SELECT count(*) FROM profile_admins WHERE telegram_id = ? AND role = ?", telegramID, domain.RoleOwner).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count owned profiles: %w", err)
	}
	return n, nil
}

// Profile implements domain.ProfileStore.
func (s *Store) Profile(ctx context.Context, profileID int64) (domain.Profile, error) {
	var r profileRow
	err := s.read.QueryRowContext(ctx, "SELECT "+profileColumns+" FROM profiles p WHERE p.id = ?", profileID).Scan(r.dest()...)
	if err != nil {
		return domain.Profile{}, fmt.Errorf("get profile: %w", notFound(err))
	}
	return r.profile(), nil
}

// UserProfiles implements domain.ProfileStore.
func (s *Store) UserProfiles(ctx context.Context, telegramID int64) (_ []domain.ProfileRole, err error) {
	rows, err := s.read.QueryContext(ctx, "SELECT "+profileColumns+`, a.role FROM profiles p
		JOIN profile_admins a ON a.profile_id = p.id WHERE a.telegram_id = ? ORDER BY p.id`, telegramID)
	if err != nil {
		return nil, fmt.Errorf("list user profiles: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var out []domain.ProfileRole
	for rows.Next() {
		var r profileRow
		var role domain.Role
		if err := rows.Scan(append(r.dest(), &role)...); err != nil {
			return nil, fmt.Errorf("scan user profile: %w", err)
		}
		out = append(out, domain.ProfileRole{Profile: r.profile(), Role: role})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list user profiles: %w", err)
	}
	return out, nil
}

// DeleteProfile implements domain.ProfileStore, related rows are deleted by cascade.
func (s *Store) DeleteProfile(ctx context.Context, profileID int64) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if err := execOne(ctx, tx, "DELETE FROM profiles WHERE id = ?", profileID); err != nil {
			return err
		}
		return deleteOrphans(ctx, tx)
	})
	if err != nil {
		return fmt.Errorf("delete profile: %w", err)
	}
	return nil
}

// deleteOrphans erases names and IDs of people without profiles.
func deleteOrphans(ctx context.Context, tx *sql.Tx) error {
	_, err := execRows(ctx, tx, `DELETE FROM users WHERE NOT EXISTS
		(SELECT 1 FROM profile_admins a WHERE a.telegram_id = users.telegram_id)`)
	return err
}

// update runs a settings statement whose last two arguments are updated_at and id.
func (s *Store) update(ctx context.Context, action string, profileID int64, query string, args ...any) error {
	if err := execOne(ctx, s.write, query, append(args, ts(s.now()), profileID)...); err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	return nil
}

// SetSetupStep implements domain.ProfileStore.
func (s *Store) SetSetupStep(ctx context.Context, profileID int64, step domain.SetupStep) error {
	return s.update(ctx, "set setup step", profileID,
		"UPDATE profiles SET setup_step = ?, draft_warned_at = NULL, updated_at = ? WHERE id = ?", step)
}

// SetEnabled implements domain.ProfileStore.
func (s *Store) SetEnabled(ctx context.Context, profileID int64, enabled bool) error {
	return s.update(ctx, "set enabled", profileID,
		"UPDATE profiles SET enabled = ?, draft_warned_at = NULL, updated_at = ? WHERE id = ?", enabled)
}

// SetBlocked implements domain.ProfileStore.
func (s *Store) SetBlocked(ctx context.Context, profileID int64, blocked bool) error {
	return s.update(ctx, "set blocked", profileID, "UPDATE profiles SET blocked = ?, updated_at = ? WHERE id = ?", blocked)
}

// SetTwitch implements domain.ProfileStore.
func (s *Store) SetTwitch(ctx context.Context, profileID int64, user domain.TwitchUser) error {
	return s.update(ctx, "set twitch channel", profileID,
		"UPDATE profiles SET twitch_user_id = ?, twitch_login = ?, draft_warned_at = NULL, updated_at = ? WHERE id = ?",
		user.ID, user.Login)
}

// SetTelegramChannel implements domain.ProfileStore.
func (s *Store) SetTelegramChannel(ctx context.Context, profileID, channelID int64, title string) error {
	return s.update(ctx, "set telegram channel", profileID, `UPDATE profiles SET telegram_channel_id = ?,
		telegram_channel_title = ?, channel_ok = 1, draft_warned_at = NULL, updated_at = ? WHERE id = ?`, channelID, title)
}

// SetChannelOK implements domain.ProfileStore.
func (s *Store) SetChannelOK(ctx context.Context, profileID int64, ok bool) (bool, error) {
	n, err := execRows(ctx, s.write, "UPDATE profiles SET channel_ok = ? WHERE id = ? AND channel_ok <> ?", ok, profileID, ok)
	if err != nil {
		return false, fmt.Errorf("set channel rights: %w", err)
	}
	return n > 0, nil
}

// SetDonateURL implements domain.ProfileStore.
func (s *Store) SetDonateURL(ctx context.Context, profileID int64, url string, manual bool) error {
	return s.update(ctx, "set donate url", profileID,
		"UPDATE profiles SET donate_url = ?, donate_url_manual = ?, draft_warned_at = NULL, updated_at = ? WHERE id = ?",
		strNull(url), manual && url != "")
}

// SetGoalEnabled implements domain.ProfileStore.
func (s *Store) SetGoalEnabled(ctx context.Context, profileID int64, enabled bool) error {
	return s.update(ctx, "set goal progress", profileID,
		"UPDATE profiles SET goal_enabled = ?, draft_warned_at = NULL, updated_at = ? WHERE id = ?", enabled)
}

// SetPostTemplate implements domain.ProfileStore.
func (s *Store) SetPostTemplate(ctx context.Context, profileID int64, template string) error {
	return s.update(ctx, "set post template", profileID,
		"UPDATE profiles SET post_template = ?, draft_warned_at = NULL, updated_at = ? WHERE id = ?", template)
}

// SetCustomImage implements domain.ProfileStore.
func (s *Store) SetCustomImage(ctx context.Context, profileID int64, fileID string) error {
	return s.update(ctx, "set custom image", profileID,
		"UPDATE profiles SET custom_image_file_id = ?, draft_warned_at = NULL, updated_at = ? WHERE id = ?", strNull(fileID))
}

// DraftsToWarn implements domain.ProfileStore.
func (s *Store) DraftsToWarn(ctx context.Context, untouchedSince time.Time) ([]int64, error) {
	return s.ids(ctx, `SELECT id FROM profiles WHERE twitch_user_id IS NULL AND updated_at <= ?
		AND draft_warned_at IS NULL ORDER BY id`, ts(untouchedSince))
}

// MarkDraftWarned implements domain.ProfileStore.
func (s *Store) MarkDraftWarned(ctx context.Context, profileID int64) error {
	err := execOne(ctx, s.write, "UPDATE profiles SET draft_warned_at = ? WHERE id = ? AND twitch_user_id IS NULL",
		ts(s.now()), profileID)
	if err != nil {
		return fmt.Errorf("mark draft warned: %w", err)
	}
	return nil
}

// ExpiredDrafts implements domain.ProfileStore.
func (s *Store) ExpiredDrafts(ctx context.Context, untouchedSince, warnedBefore time.Time) ([]int64, error) {
	return s.ids(ctx, `SELECT id FROM profiles WHERE twitch_user_id IS NULL AND updated_at <= ?
		AND draft_warned_at <= ? ORDER BY id`, ts(untouchedSince), ts(warnedBefore))
}

// DeleteExpiredDraft implements domain.ProfileStore.
func (s *Store) DeleteExpiredDraft(ctx context.Context, profileID int64, untouchedSince, warnedBefore time.Time) (bool, error) {
	var n int64
	err := s.tx(ctx, func(tx *sql.Tx) (err error) {
		n, err = execRows(ctx, tx, `DELETE FROM profiles WHERE id = ? AND twitch_user_id IS NULL AND updated_at <= ?
			AND draft_warned_at <= ?`, profileID, ts(untouchedSince), ts(warnedBefore))
		if err != nil || n == 0 {
			return err
		}
		return deleteOrphans(ctx, tx)
	})
	if err != nil {
		return false, fmt.Errorf("delete expired draft: %w", err)
	}
	return n > 0, nil
}
