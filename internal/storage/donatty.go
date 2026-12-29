package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const (
	colAccess  = "access_token"
	colRefresh = "refresh_token"
)

func (s *Store) donattyConnection(ctx context.Context, db rowQuerier, profileID int64) (domain.DonattyConnection, error) {
	c := domain.DonattyConnection{ProfileID: profileID}
	var access, refresh []byte
	var expires, refreshed sql.NullTime
	err := db.QueryRowContext(ctx, `SELECT streamer_id, display_name, donate_page_url, access_token_enc, refresh_token_enc,
		access_expires_at, refreshed_at, status FROM donatty_connections WHERE profile_id = ?`, profileID).
		Scan(&c.Account.StreamerID, &c.Account.DisplayName, &c.Account.DonatePageURL, &access, &refresh, &expires, &refreshed, &c.Status)
	if err != nil {
		return domain.DonattyConnection{}, notFound(err)
	}
	c.Tokens.AccessExpiresAt, c.Tokens.RefreshedAt = utc(expires), utc(refreshed)
	var errAccess, errRefresh error
	c.Tokens.Access, errAccess = s.box.open(access, label(colAccess, profileID))
	c.Tokens.Refresh, errRefresh = s.box.open(refresh, label(colRefresh, profileID))
	if errAccess != nil || errRefresh != nil {
		// The encryption key was replaced: only a new login helps.
		c.Tokens = domain.DonattyTokens{}
		c.Status = domain.DonattyReconnectRequired
	}
	return c, nil
}

// DonattyConnection implements domain.DonattyStore. Tokens that cannot be
// decrypted are reported as a connection that requires a new login.
func (s *Store) DonattyConnection(ctx context.Context, profileID int64) (domain.DonattyConnection, error) {
	c, err := s.donattyConnection(ctx, s.read, profileID)
	if err != nil {
		return domain.DonattyConnection{}, fmt.Errorf("get donatty connection: %w", err)
	}
	return c, nil
}

func donattySlotFree(ctx context.Context, db rowQuerier, profileID int64, limit int) (bool, error) {
	if limit <= 0 {
		return true, nil
	}
	var used int
	err := db.QueryRowContext(ctx, "SELECT count(*) FROM donatty_connections WHERE profile_id <> ? AND status <> ?",
		profileID, domain.DonattyReconnectRequired).Scan(&used)
	if err != nil {
		return false, fmt.Errorf("count donatty connections: %w", err)
	}
	return used < limit, nil
}

// DonattySlotFree implements domain.DonattyStore.
func (s *Store) DonattySlotFree(ctx context.Context, profileID int64, limit int) (bool, error) {
	return donattySlotFree(ctx, s.read, profileID, limit)
}

// SaveDonattyConnection implements domain.DonattyStore.
func (s *Store) SaveDonattyConnection(ctx context.Context, c domain.DonattyConnection, limit int) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := execRows(ctx, tx, "DELETE FROM donatty_connections WHERE streamer_id = ? AND profile_id <> ? AND status = ?",
			c.Account.StreamerID, c.ProfileID, domain.DonattyReconnectRequired); err != nil {
			return err
		}
		var used int
		err := tx.QueryRowContext(ctx, "SELECT count(*) FROM donatty_connections WHERE streamer_id = ? AND profile_id <> ?",
			c.Account.StreamerID, c.ProfileID).Scan(&used)
		if err != nil {
			return fmt.Errorf("find donatty account: %w", err)
		}
		if used > 0 {
			return domain.ErrDonattyAccountUsed
		}
		free, err := donattySlotFree(ctx, tx, c.ProfileID, limit)
		if err != nil {
			return err
		}
		if !free {
			return domain.ErrDonattyLimit
		}
		_, err = execRows(ctx, tx, `INSERT INTO donatty_connections (profile_id, streamer_id, display_name, donate_page_url,
			access_token_enc, refresh_token_enc, access_expires_at, refreshed_at, status) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (profile_id) DO UPDATE SET streamer_id = excluded.streamer_id, display_name = excluded.display_name,
			donate_page_url = excluded.donate_page_url, access_token_enc = excluded.access_token_enc,
			refresh_token_enc = excluded.refresh_token_enc, access_expires_at = excluded.access_expires_at,
			refreshed_at = excluded.refreshed_at, status = excluded.status, loss_notified = 0`,
			c.ProfileID, c.Account.StreamerID, c.Account.DisplayName, c.Account.DonatePageURL,
			s.box.seal(c.Tokens.Access, label(colAccess, c.ProfileID)), s.box.seal(c.Tokens.Refresh, label(colRefresh, c.ProfileID)),
			ts(c.Tokens.AccessExpiresAt), ts(c.Tokens.RefreshedAt), domain.DonattyActive)
		return err
	})
	if err != nil {
		return fmt.Errorf("save donatty connection: %w", err)
	}
	return nil
}

// DeleteDonattyConnection implements domain.DonattyStore.
func (s *Store) DeleteDonattyConnection(ctx context.Context, profileID int64) error {
	if err := execOne(ctx, s.write, "DELETE FROM donatty_connections WHERE profile_id = ?", profileID); err != nil {
		return fmt.Errorf("delete donatty connection: %w", err)
	}
	return nil
}

// BeginDonattyRefresh implements domain.DonattyStore.
func (s *Store) BeginDonattyRefresh(ctx context.Context, profileID int64) (domain.DonattyConnection, error) {
	var c domain.DonattyConnection
	err := s.tx(ctx, func(tx *sql.Tx) (err error) {
		if c, err = s.donattyConnection(ctx, tx, profileID); err != nil {
			return err
		}
		switch c.Status {
		case domain.DonattyRefreshing:
			return domain.ErrRefreshInProgress
		case domain.DonattyReconnectRequired:
			return domain.ErrReconnectRequired
		}
		c.Status = domain.DonattyRefreshing
		return execOne(ctx, tx, "UPDATE donatty_connections SET status = ? WHERE profile_id = ?", domain.DonattyRefreshing, profileID)
	})
	if err != nil {
		return domain.DonattyConnection{}, fmt.Errorf("begin donatty refresh: %w", err)
	}
	return c, nil
}

// CompleteDonattyRefresh implements domain.DonattyStore.
func (s *Store) CompleteDonattyRefresh(ctx context.Context, profileID int64, t domain.DonattyTokens) error {
	err := execOne(ctx, s.write, `UPDATE donatty_connections SET access_token_enc = ?, refresh_token_enc = ?,
		access_expires_at = ?, refreshed_at = ?, status = ? WHERE profile_id = ? AND status = ?`,
		s.box.seal(t.Access, label(colAccess, profileID)), s.box.seal(t.Refresh, label(colRefresh, profileID)),
		ts(t.AccessExpiresAt), ts(t.RefreshedAt), domain.DonattyActive, profileID, domain.DonattyRefreshing)
	if err != nil {
		return fmt.Errorf("complete donatty refresh: %w", err)
	}
	return nil
}

// CancelDonattyRefresh implements domain.DonattyStore.
func (s *Store) CancelDonattyRefresh(ctx context.Context, profileID int64) error {
	err := execOne(ctx, s.write, "UPDATE donatty_connections SET status = ? WHERE profile_id = ? AND status = ?",
		domain.DonattyActive, profileID, domain.DonattyRefreshing)
	if err != nil {
		return fmt.Errorf("cancel donatty refresh: %w", err)
	}
	return nil
}

// RequireDonattyReconnect implements domain.DonattyStore.
func (s *Store) RequireDonattyReconnect(ctx context.Context, profileID int64) (bool, error) {
	n, err := execRows(ctx, s.write, "UPDATE donatty_connections SET status = ?, loss_notified = 0 WHERE profile_id = ? AND status <> ?",
		domain.DonattyReconnectRequired, profileID, domain.DonattyReconnectRequired)
	if err != nil {
		return false, fmt.Errorf("require donatty reconnect: %w", err)
	}
	return n > 0, nil
}

// UnreportedDonattyLosses implements domain.DonattyStore.
func (s *Store) UnreportedDonattyLosses(ctx context.Context) ([]int64, error) {
	return s.ids(ctx, "SELECT profile_id FROM donatty_connections WHERE status = ? AND loss_notified = 0 ORDER BY profile_id",
		domain.DonattyReconnectRequired)
}

// MarkDonattyLossReported implements domain.DonattyStore.
func (s *Store) MarkDonattyLossReported(ctx context.Context, profileID int64) error {
	err := execOne(ctx, s.write, "UPDATE donatty_connections SET loss_notified = 1 WHERE profile_id = ? AND status = ?",
		profileID, domain.DonattyReconnectRequired)
	if err != nil {
		return fmt.Errorf("mark donatty loss reported: %w", err)
	}
	return nil
}

// InterruptedDonattyRefreshes implements domain.DonattyStore.
func (s *Store) InterruptedDonattyRefreshes(ctx context.Context) ([]int64, error) {
	return s.ids(ctx, "SELECT profile_id FROM donatty_connections WHERE status = ? ORDER BY profile_id", domain.DonattyRefreshing)
}

// StaleDonattyConnections implements domain.DonattyStore.
func (s *Store) StaleDonattyConnections(ctx context.Context, refreshedBefore time.Time) ([]int64, error) {
	return s.ids(ctx, "SELECT profile_id FROM donatty_connections WHERE status = ? AND refreshed_at <= ? ORDER BY refreshed_at",
		domain.DonattyActive, ts(refreshedBefore))
}

// CountDonattyConnections implements domain.DonattyStore.
func (s *Store) CountDonattyConnections(ctx context.Context) (int, error) {
	var n int
	err := s.read.QueryRowContext(ctx, "SELECT count(*) FROM donatty_connections WHERE status <> ?", domain.DonattyReconnectRequired).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count donatty connections: %w", err)
	}
	return n, nil
}
