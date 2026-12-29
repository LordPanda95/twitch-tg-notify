package storage

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"fmt"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const colVerifier = "code_verifier"

// CreateLogin implements domain.LoginStore.
func (s *Store) CreateLogin(ctx context.Context, linkHash string, login domain.Login) error {
	_, err := execRows(ctx, s.write, `INSERT INTO oauth_states (link_hash, provider, profile_id, telegram_id, expires_at)
		VALUES (?, ?, ?, ?, ?)`, linkHash, login.Provider, login.ProfileID, login.TelegramID, ts(login.ExpiresAt))
	if err != nil {
		return fmt.Errorf("create login: %w", err)
	}
	return nil
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) loginByLink(ctx context.Context, db rowQuerier, linkHash string) (domain.Login, error) {
	var l domain.Login
	var expires sql.NullTime
	err := db.QueryRowContext(ctx, "SELECT provider, profile_id, telegram_id, expires_at FROM oauth_states WHERE link_hash = ?",
		linkHash).Scan(&l.Provider, &l.ProfileID, &l.TelegramID, &expires)
	if err != nil {
		return domain.Login{}, notFound(err)
	}
	l.ExpiresAt = utc(expires)
	if !s.now().Before(l.ExpiresAt) {
		return domain.Login{}, domain.ErrExpired
	}
	return l, nil
}

// LoginByLink implements domain.LoginStore.
func (s *Store) LoginByLink(ctx context.Context, linkHash string) (domain.Login, error) {
	l, err := s.loginByLink(ctx, s.read, linkHash)
	if err != nil {
		return domain.Login{}, fmt.Errorf("get login: %w", err)
	}
	return l, nil
}

// StartLogin implements domain.LoginStore.
func (s *Store) StartLogin(ctx context.Context, linkHash string, start domain.LoginStart) (domain.Login, error) {
	var l domain.Login
	err := s.tx(ctx, func(tx *sql.Tx) (err error) {
		if l, err = s.loginByLink(ctx, tx, linkHash); err != nil {
			return err
		}
		var verifier []byte
		if start.CodeVerifier != "" {
			verifier = s.box.seal(start.CodeVerifier, label(colVerifier, l.ProfileID))
		}
		return execOne(ctx, tx, `UPDATE oauth_states SET state_hash = ?, browser_hash = ?, code_verifier_enc = ?
			WHERE link_hash = ? AND profile_id = ?`, start.StateHash, start.BrowserHash, verifier, linkHash, l.ProfileID)
	})
	if err != nil {
		return domain.Login{}, fmt.Errorf("start login: %w", err)
	}
	l.CodeVerifier = start.CodeVerifier
	return l, nil
}

// FinishLogin implements domain.LoginStore.
func (s *Store) FinishLogin(ctx context.Context, stateHash, browserHash string) (domain.Login, error) {
	var l domain.Login
	var expires sql.NullTime
	var browser sql.NullString
	var verifier []byte
	err := s.tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `DELETE FROM oauth_states WHERE state_hash = ?
			RETURNING provider, profile_id, telegram_id, expires_at, browser_hash, code_verifier_enc`, stateHash).
			Scan(&l.Provider, &l.ProfileID, &l.TelegramID, &expires, &browser, &verifier)
		return notFound(err)
	})
	if err != nil {
		return domain.Login{}, fmt.Errorf("finish login: %w", err)
	}
	l.ExpiresAt = utc(expires)
	if !s.now().Before(l.ExpiresAt) {
		return l, fmt.Errorf("finish login: %w", domain.ErrExpired)
	}
	if browserHash == "" || subtle.ConstantTimeCompare([]byte(browser.String), []byte(browserHash)) != 1 {
		return l, fmt.Errorf("finish login: %w", domain.ErrBrowserMismatch)
	}
	if verifier != nil {
		if l.CodeVerifier, err = s.box.open(verifier, label(colVerifier, l.ProfileID)); err != nil {
			return l, fmt.Errorf("finish login: %w", err)
		}
	}
	return l, nil
}

// DeleteExpiredLogins implements domain.LoginStore.
func (s *Store) DeleteExpiredLogins(ctx context.Context) error {
	if _, err := execRows(ctx, s.write, "DELETE FROM oauth_states WHERE expires_at <= ?", ts(s.now())); err != nil {
		return fmt.Errorf("delete expired logins: %w", err)
	}
	return nil
}
