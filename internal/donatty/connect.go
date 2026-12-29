package donatty

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const maxDonateURL = 2048

var errNotConfigured = errors.New("donatty application is not configured")

// Connect implements domain.DonattyAuth. ErrTemporary means that Donatty is
// unavailable, other errors that the sign-in is not valid. A new sign-in is
// needed in both cases.
func (c *Client) Connect(ctx context.Context, profileID int64, code, codeVerifier string) (domain.DonattyAccount, error) {
	account, err := c.connect(ctx, profileID, code, codeVerifier)
	if err != nil {
		c.log.WarnContext(ctx, "donatty was not connected", logging.Event("donatty_connect_failed"),
			logging.Profile(profileID), logging.Err(err))
		return domain.DonattyAccount{}, fmt.Errorf("connect donatty: %w", err)
	}
	c.log.InfoContext(ctx, "donatty connected", logging.Event("donatty_connected"), logging.Profile(profileID))
	return account, nil
}

func (c *Client) connect(ctx context.Context, profileID int64, code, codeVerifier string) (domain.DonattyAccount, error) {
	var none domain.DonattyAccount
	if !c.Enabled() {
		return none, errNotConfigured
	}
	unlock, err := c.lock(ctx, profileID)
	if err != nil {
		return none, err
	}
	defer unlock()

	free, err := c.opts.Store.DonattySlotFree(ctx, profileID, c.opts.MaxConnections)
	if err != nil {
		return none, err
	}
	if !free {
		return none, domain.ErrDonattyLimit
	}
	old, err := c.opts.Store.DonattyConnection(ctx, profileID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return none, err
	}

	tokens, err := c.exchange(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {c.opts.RedirectURL},
		"code_verifier": {codeVerifier},
	})
	if err != nil {
		var refused *statusError
		if !errors.As(err, &refused) || refused.code == "" || refused.code == codeInvalidClient {
			err = fmt.Errorf("%w: %w", domain.ErrTemporary, err)
		}
		return none, err
	}

	// The streamer has granted access: finish even if the browser is closed.
	ctx = context.WithoutCancel(ctx)
	account, err := c.account(ctx, tokens.Access)
	if err == nil {
		err = c.persist(ctx, func(ctx context.Context) error {
			return c.opts.Store.SaveDonattyConnection(ctx, domain.DonattyConnection{
				ProfileID: profileID, Account: account, Tokens: tokens, Status: domain.DonattyActive,
			}, c.opts.MaxConnections)
		})
	}
	if err != nil {
		// Revoking a refresh token takes all access of the application to the
		// account. Unless the account is certainly not used by this or another
		// profile, it is better to forget the new tokens than to break what
		// works. They expire by themselves.
		usedHere := old.Status == domain.DonattyActive && account.StreamerID == old.Account.StreamerID
		if errors.Is(err, domain.ErrDonattyLimit) && !usedHere {
			_ = c.revoke(ctx, profileID, tokens.Refresh)
		}
		return none, err
	}
	if old.Tokens.Refresh != "" && old.Account.StreamerID != account.StreamerID {
		_ = c.revoke(ctx, profileID, old.Tokens.Refresh)
	}
	return account, nil
}

func (c *Client) account(ctx context.Context, access string) (domain.DonattyAccount, error) {
	ctx, cancel := context.WithTimeout(ctx, callBudget)
	defer cancel()
	var r struct {
		ID            string `json:"id"`
		Slug          string `json:"slug"`
		DisplayName   string `json:"displayName"`
		DonatePageURL string `json:"donatePageUrl"`
	}
	err := c.getJSON(ctx, "/v1/streamer", access, shortWait, &r)
	if err == nil && r.ID == "" {
		err = errMalformed
	}
	if err != nil {
		return domain.DonattyAccount{}, fmt.Errorf("get donatty account: %w: %w", domain.ErrTemporary, err)
	}
	if r.DisplayName == "" {
		r.DisplayName = r.Slug
	}
	return domain.DonattyAccount{StreamerID: r.ID, DisplayName: r.DisplayName, DonatePageURL: safeURL(r.DonatePageURL)}, nil
}

// safeURL returns an empty string for links that must not be shown to viewers.
func safeURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || len(s) > maxDonateURL || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return s
}

// Disconnect implements domain.DonattyAuth.
func (c *Client) Disconnect(ctx context.Context, profileID int64) error {
	unlock, err := c.lock(ctx, profileID)
	if err != nil {
		return fmt.Errorf("disconnect donatty: %w", err)
	}
	defer unlock()
	conn, err := c.opts.Store.DonattyConnection(ctx, profileID)
	if err != nil {
		return fmt.Errorf("disconnect donatty: %w", err)
	}
	// The token cannot be decrypted after the encryption key was replaced.
	revokeErr := errors.New("revoke donatty access: token is not readable")
	if conn.Tokens.Refresh != "" {
		revokeErr = c.revoke(ctx, profileID, conn.Tokens.Refresh)
	}
	deleteErr := c.persist(ctx, func(ctx context.Context) error {
		return c.opts.Store.DeleteDonattyConnection(ctx, profileID)
	})
	if errors.Is(deleteErr, domain.ErrNotFound) {
		deleteErr = nil // already deleted
	}
	if deleteErr == nil {
		c.log.InfoContext(ctx, "donatty disconnected", logging.Event("donatty_disconnected"), logging.Profile(profileID))
	}
	if err := errors.Join(revokeErr, deleteErr); err != nil {
		return fmt.Errorf("disconnect donatty: %w", err)
	}
	return nil
}

// revoke takes away the access of the application. Repeating it is safe.
func (c *Client) revoke(ctx context.Context, profileID int64, refreshToken string) error {
	err := errNotConfigured
	if c.Enabled() {
		budget, cancel := context.WithTimeout(ctx, callBudget)
		defer cancel()
		_, err = c.sendRetrying(budget, request{method: http.MethodPost, path: "/oauth/revoke", form: url.Values{
			"token":           {refreshToken},
			"token_type_hint": {"refresh_token"},
			"client_id":       {c.opts.ClientID},
			"client_secret":   {c.opts.ClientSecret},
		}}, shortWait)
	}
	if err != nil {
		c.log.WarnContext(ctx, "donatty access was not revoked", logging.Event("donatty_revoke_failed"),
			logging.Profile(profileID), logging.Err(err))
		return fmt.Errorf("revoke donatty access: %w", err)
	}
	return nil
}
