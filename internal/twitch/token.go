package twitch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

// tokenRenewMargin is how long before expiry the app token is replaced.
const tokenRenewMargin = 10 * time.Minute

// appToken caches the application token. The lock is a channel, so waiting for
// a renewal by another goroutine respects the context.
type appToken struct {
	lock    chan struct{}
	value   string
	renewAt time.Time
}

type tokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
}

// requestToken gets a token with the given grant parameters.
func (c *Client) requestToken(ctx context.Context, grant url.Values, once bool) (tokenResponse, error) {
	grant.Set("client_id", c.clientID)
	grant.Set("client_secret", c.clientSecret)
	var token tokenResponse
	err := c.send(ctx, request{url: tokenEndpoint, form: grant, limit: maxAPIResponse, once: once, decode: func(data []byte) error {
		token = tokenResponse{}
		// The cause is dropped everywhere: it may quote the response.
		if json.Unmarshal(data, &token) != nil || token.AccessToken == "" {
			return errMalformed
		}
		return nil
	}})
	return token, err
}

// appAccessToken returns a valid token. A token equal to rejected is replaced.
func (c *Client) appAccessToken(ctx context.Context, rejected string) (string, error) {
	select {
	case c.token.lock <- struct{}{}:
		defer func() { <-c.token.lock }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if c.token.value != "" && c.token.value != rejected && c.now().Before(c.token.renewAt) {
		return c.token.value, nil
	}
	c.token.value = ""
	requested := c.now()
	token, err := c.requestToken(ctx, url.Values{"grant_type": {"client_credentials"}}, false)
	if err != nil {
		return "", fmt.Errorf("get app token: %w", err)
	}
	lifetime := time.Duration(token.ExpiresIn) * time.Second
	c.token.value = token.AccessToken
	c.token.renewAt = requested.Add(max(lifetime-tokenRenewMargin, lifetime/2))
	c.log.InfoContext(ctx, "app token renewed", logging.Event(eventTokenRenewed))
	return token.AccessToken, nil
}

// sendAsApp performs a request with the app token and renews it once after 401.
func (c *Client) sendAsApp(ctx context.Context, r request) error {
	token, err := c.appAccessToken(ctx, "")
	if err != nil {
		return err
	}
	r.bearer = token
	if err = c.send(ctx, r); !hasStatus(err, http.StatusUnauthorized) {
		return err
	}
	if r.bearer, err = c.appAccessToken(ctx, token); err != nil {
		return err
	}
	return c.send(ctx, r)
}
