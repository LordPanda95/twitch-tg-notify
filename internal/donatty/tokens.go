package donatty

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	// expiryMargin is how long an access token must still live to be used.
	expiryMargin     = time.Minute
	defaultAccessTTL = time.Hour
	maxAccessTTL     = 24 * time.Hour

	exchangeAttempts = 3
	storeAttempts    = 4
	storeTimeout     = 5 * time.Second
	noticeTimeout    = 10 * time.Second
)

// errNotSent means the exchange certainly did not reach Donatty.
var errNotSent = errors.New("connection was not established")

// exchange gets a token pair for a code or a refresh token. The request is
// repeated only while the connection cannot be established. Errors:
//
//   - errNotSent, *domain.RetryAfterError, *statusError with an OAuth code:
//     Donatty has not used the code or token, except for invalid_grant;
//   - domain.ErrOutcomeUnknown: it may have been used.
//
// An attempt that has started is not interrupted by ctx.
func (c *Client) exchange(ctx context.Context, form url.Values) (domain.DonattyTokens, error) {
	form.Set("client_id", c.opts.ClientID)
	form.Set("client_secret", c.opts.ClientSecret)
	for i := 0; ; i++ {
		if ctx.Err() != nil {
			return domain.DonattyTokens{}, fmt.Errorf("%w: %w", errNotSent, ctx.Err())
		}
		started := c.opts.Now()
		body, sent, err := c.send(context.WithoutCancel(ctx),
			request{method: http.MethodPost, path: "/oauth/token", form: form, timeout: exchangeTimeout})
		if err == nil {
			return parseTokens(body, started)
		}
		if sent {
			return domain.DonattyTokens{}, classify(err)
		}
		if i == exchangeAttempts-1 || c.opts.Sleep(ctx, retryDelays[i]) != nil {
			return domain.DonattyTokens{}, fmt.Errorf("%w: %w", errNotSent, err)
		}
	}
}

func classify(err error) error {
	var limited *domain.RetryAfterError
	var refused *statusError
	switch {
	case errors.As(err, &limited):
		return err
	case errors.As(err, &refused) && refused.code != "":
		return err
	}
	return fmt.Errorf("%w: %w", domain.ErrOutcomeUnknown, err)
}

func parseTokens(body []byte, now time.Time) (domain.DonattyTokens, error) {
	var r struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if json.Unmarshal(body, &r) != nil || r.AccessToken == "" || r.RefreshToken == "" {
		return domain.DonattyTokens{}, fmt.Errorf("%w: %w", domain.ErrOutcomeUnknown, errMalformed)
	}
	ttl := defaultAccessTTL
	if r.ExpiresIn > 0 {
		ttl = time.Duration(min(r.ExpiresIn, int64(maxAccessTTL/time.Second))) * time.Second
	}
	return domain.DonattyTokens{Access: r.AccessToken, Refresh: r.RefreshToken, AccessExpiresAt: now.Add(ttl), RefreshedAt: now}, nil
}

func (c *Client) usable(conn domain.DonattyConnection) bool {
	return conn.Status == domain.DonattyActive && conn.Tokens.AccessExpiresAt.After(c.opts.Now().Add(expiryMargin))
}

// accessToken returns a working access token and refreshes it if needed.
// Rejected is a token that Donatty has just refused, or an empty string.
func (c *Client) accessToken(ctx context.Context, profileID int64, rejected string) (string, error) {
	conn, err := c.opts.Store.DonattyConnection(ctx, profileID)
	if err != nil {
		return "", err
	}
	if c.usable(conn) && conn.Tokens.Access != rejected {
		return conn.Tokens.Access, nil
	}
	// Without tokens the connection could not be decrypted, and the owner may
	// not know about it yet. This case is handled under the lock.
	if conn.Status == domain.DonattyReconnectRequired && conn.Tokens.Refresh != "" {
		return "", domain.ErrReconnectRequired
	}

	unlock, err := c.lock(ctx, profileID)
	if err != nil {
		return "", err
	}
	defer unlock()
	// Another caller may have refreshed the token while this one waited.
	conn, err = c.opts.Store.DonattyConnection(ctx, profileID)
	if err != nil {
		return "", err
	}
	if c.usable(conn) && conn.Tokens.Access != rejected {
		return conn.Tokens.Access, nil
	}
	tokens, err := c.refresh(ctx, profileID)
	return tokens.Access, err
}

// refresh exchanges the refresh token. The caller holds the lock.
func (c *Client) refresh(ctx context.Context, profileID int64) (domain.DonattyTokens, error) {
	started := c.opts.Now()
	conn, err := c.beginRefresh(ctx, profileID)
	if err != nil {
		return domain.DonattyTokens{}, err
	}
	tokens, err := c.exchange(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {conn.Tokens.Refresh},
	})
	if err == nil {
		if err := c.saveRefreshed(ctx, profileID, tokens); err != nil {
			return domain.DonattyTokens{}, err
		}
		c.log.InfoContext(ctx, "tokens refreshed", logging.Event("donatty_tokens_refreshed"), logging.Profile(profileID),
			logging.Since(c.opts.Now().Sub(started)))
		return tokens, nil
	}

	var refused *statusError
	switch {
	case errors.Is(err, domain.ErrOutcomeUnknown),
		errors.As(err, &refused) && refused.code == codeInvalidGrant:
		return domain.DonattyTokens{}, c.connectionLost(ctx, profileID, err)
	case refused != nil:
		// The application is set up incorrectly, the token was not used.
		c.log.ErrorContext(ctx, "donatty rejected the application", logging.Event("donatty_client_rejected"),
			logging.Profile(profileID), slog.Int("status", refused.status), logging.Err(err))
		err = fmt.Errorf("%w: %w", domain.ErrTemporary, err)
	default:
		c.log.WarnContext(ctx, "token refresh postponed", logging.Event("donatty_refresh_postponed"),
			logging.Profile(profileID), logging.Err(err))
		if !errors.Is(err, domain.ErrTemporary) && ctx.Err() == nil {
			err = fmt.Errorf("%w: %w", domain.ErrTemporary, err)
		}
	}
	c.cancelRefresh(ctx, profileID)
	return domain.DonattyTokens{}, fmt.Errorf("refresh donatty token: %w", err)
}

func (c *Client) beginRefresh(ctx context.Context, profileID int64) (domain.DonattyConnection, error) {
	// Detached: an interrupted transaction could leave the status changed.
	begin, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	conn, err := c.opts.Store.BeginDonattyRefresh(begin, profileID)
	switch {
	case err == nil:
		return conn, nil
	case errors.Is(err, domain.ErrReconnectRequired):
		return conn, c.connectionLost(ctx, profileID, err)
	case errors.Is(err, domain.ErrRefreshInProgress):
		// No exchange is running because the lock is held: an earlier result
		// could not be saved. Recover will handle it.
		return conn, fmt.Errorf("%w: %w", domain.ErrTemporary, err)
	}
	return conn, err
}

// saveRefreshed must succeed whenever possible: the old token is already useless.
func (c *Client) saveRefreshed(ctx context.Context, profileID int64, tokens domain.DonattyTokens) error {
	err := c.persist(ctx, func(ctx context.Context) error {
		return c.opts.Store.CompleteDonattyRefresh(ctx, profileID, tokens)
	})
	if err == nil {
		return nil
	}
	if errors.Is(err, domain.ErrNotFound) {
		// Either an earlier attempt was saved but reported a failure, or the
		// connection was deleted.
		var saved domain.DonattyConnection
		readErr := c.persist(ctx, func(ctx context.Context) (err error) {
			saved, err = c.opts.Store.DonattyConnection(ctx, profileID)
			return err
		})
		if readErr == nil && saved.Status == domain.DonattyActive && saved.Tokens.Refresh == tokens.Refresh {
			return nil
		}
		if errors.Is(readErr, domain.ErrNotFound) {
			_ = c.revoke(context.WithoutCancel(ctx), profileID, tokens.Refresh)
			return fmt.Errorf("save donatty tokens: %w", err)
		}
	}
	c.log.ErrorContext(ctx, "new tokens were not saved", logging.Event("donatty_tokens_not_saved"),
		logging.Profile(profileID), logging.Err(err))
	return fmt.Errorf("save donatty tokens: %w: %w", domain.ErrTemporary, err)
}

func (c *Client) cancelRefresh(ctx context.Context, profileID int64) {
	err := c.persist(ctx, func(ctx context.Context) error { return c.opts.Store.CancelDonattyRefresh(ctx, profileID) })
	if err != nil {
		c.log.ErrorContext(ctx, "refresh was not cancelled", logging.Event("donatty_refresh_cancel_failed"),
			logging.Profile(profileID), logging.Err(err))
	}
}

// connectionLost asks for a new login and tells the owner once (FR-21). It
// always returns an error that matches ErrReconnectRequired. The caller holds the lock.
func (c *Client) connectionLost(ctx context.Context, profileID int64, cause error) error {
	result := cause
	if !errors.Is(cause, domain.ErrReconnectRequired) {
		result = fmt.Errorf("%w: %w", domain.ErrReconnectRequired, cause)
	}
	var changed bool
	err := c.persist(ctx, func(ctx context.Context) error {
		ok, err := c.opts.Store.RequireDonattyReconnect(ctx, profileID)
		changed = changed || ok
		return err
	})
	if err != nil {
		c.log.ErrorContext(ctx, "connection status was not saved", logging.Event("donatty_status_not_saved"),
			logging.Profile(profileID), logging.Err(err))
		return errors.Join(result, err)
	}
	if !changed {
		return result
	}
	c.log.WarnContext(ctx, "donatty access lost", logging.Event("donatty_reconnect_required"),
		logging.Profile(profileID), logging.Err(cause))
	c.notifyLost(ctx, profileID)
	return result
}

func (c *Client) notifyLost(ctx context.Context, profileID int64) {
	c.mu.Lock()
	notifier := c.notifier
	c.mu.Unlock()
	err := errors.New("notifier is not set")
	if notifier != nil {
		notify, cancel := context.WithTimeout(context.WithoutCancel(ctx), noticeTimeout)
		defer cancel()
		err = notifier.Notify(notify, profileID, domain.NoticeDonattyLost)
	}
	if err != nil {
		c.log.ErrorContext(ctx, "owner was not notified", logging.Event("donatty_notice_failed"),
			logging.Profile(profileID), logging.Err(err))
		return
	}
	err = c.persist(ctx, func(ctx context.Context) error { return c.opts.Store.MarkDonattyLossReported(ctx, profileID) })
	if err != nil {
		c.log.ErrorContext(ctx, "notice was not marked as sent", logging.Event("donatty_status_not_saved"),
			logging.Profile(profileID), logging.Err(err))
	}
}

// persist runs a short database operation that must not be lost on shutdown.
func (c *Client) persist(ctx context.Context, op func(context.Context) error) error {
	ctx = context.WithoutCancel(ctx)
	for i := 0; ; i++ {
		attempt, cancel := context.WithTimeout(ctx, storeTimeout)
		err := op(attempt)
		cancel()
		if err == nil || i == storeAttempts-1 || errors.Is(err, domain.ErrNotFound) ||
			errors.Is(err, domain.ErrDonattyLimit) || errors.Is(err, domain.ErrDonattyAccountUsed) {
			return err
		}
		if c.opts.Sleep(ctx, retryDelays[i]) != nil {
			return err
		}
	}
}

// Recover handles exchanges interrupted by a crash: their outcome is unknown,
// so the streamers have to sign in again. It also repeats notices that were not
// delivered. Call it at start and periodically.
func (c *Client) Recover(ctx context.Context) error {
	if !c.Enabled() {
		return nil
	}
	ids, err := c.opts.Store.InterruptedDonattyRefreshes(ctx)
	if err != nil {
		return fmt.Errorf("recover donatty connections: %w", err)
	}
	var failed []error
	for _, id := range ids {
		if err := c.recoverProfile(ctx, id); err != nil {
			failed = append(failed, fmt.Errorf("recover donatty connection of profile %d: %w", id, err))
		}
	}
	if ids, err = c.opts.Store.UnreportedDonattyLosses(ctx); err != nil {
		failed = append(failed, fmt.Errorf("find unreported donatty losses: %w", err))
	}
	for _, id := range ids {
		if err := c.repeatNotice(ctx, id); err != nil {
			failed = append(failed, fmt.Errorf("repeat donatty notice of profile %d: %w", id, err))
		}
	}
	return errors.Join(failed...)
}

// repeatNotice takes the lock, so a notice being sent right now is not doubled.
func (c *Client) repeatNotice(ctx context.Context, profileID int64) error {
	unlock, err := c.lock(ctx, profileID)
	if err != nil {
		return err
	}
	defer unlock()
	ids, err := c.opts.Store.UnreportedDonattyLosses(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(ids, profileID) {
		c.notifyLost(ctx, profileID)
	}
	return nil
}

func (c *Client) recoverProfile(ctx context.Context, profileID int64) error {
	unlock, err := c.lock(ctx, profileID)
	if err != nil {
		return err
	}
	defer unlock()
	conn, err := c.opts.Store.DonattyConnection(ctx, profileID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if conn.Status == domain.DonattyActive {
		return nil // an exchange was running and has finished
	}
	err = c.connectionLost(ctx, profileID, domain.ErrOutcomeUnknown)
	if saved, readErr := c.opts.Store.DonattyConnection(ctx, profileID); readErr == nil && saved.Status == domain.DonattyReconnectRequired {
		return nil
	}
	return err
}

// RefreshStale renews connections that were not used for a week, so that they
// do not expire. Lost connections are reported to their owners and are not errors.
func (c *Client) RefreshStale(ctx context.Context) error {
	if !c.Enabled() {
		return nil
	}
	before := c.opts.Now().Add(-staleAfter)
	ids, err := c.opts.Store.StaleDonattyConnections(ctx, before)
	if err != nil {
		return fmt.Errorf("refresh stale donatty connections: %w", err)
	}
	var failed []error
	for _, id := range ids {
		if ctx.Err() != nil {
			failed = append(failed, ctx.Err())
			break
		}
		err := c.refreshStale(ctx, id, before)
		if err == nil || errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrReconnectRequired) {
			continue
		}
		failed = append(failed, fmt.Errorf("profile %d: %w", id, err))
		var limited *domain.RetryAfterError
		if errors.As(err, &limited) {
			_ = c.opts.Sleep(ctx, min(limited.After, defaultRetryAfter))
		}
	}
	return errors.Join(failed...)
}

func (c *Client) refreshStale(ctx context.Context, profileID int64, before time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, callBudget)
	defer cancel()
	unlock, err := c.lock(ctx, profileID)
	if err != nil {
		return err
	}
	defer unlock()
	conn, err := c.opts.Store.DonattyConnection(ctx, profileID)
	if err != nil {
		return err
	}
	if conn.Status == domain.DonattyActive && conn.Tokens.RefreshedAt.After(before) {
		return nil
	}
	_, err = c.refresh(ctx, profileID)
	return err
}
