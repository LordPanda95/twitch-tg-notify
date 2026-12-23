package twitch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	// loginScope is empty because the bot needs no permissions. The Twitch
	// documentation does not say whether that is allowed. If Twitch rejects an
	// empty value, the fallback is "openid".
	loginScope = ""

	revokeTimeout = 15 * time.Second
)

// The login becomes a part of links, so it is checked.
var (
	loginPattern  = regexp.MustCompile(`^[A-Za-z0-9_]{1,50}$`)
	userIDPattern = regexp.MustCompile(`^[0-9]{1,20}$`)
)

func validLogin(s string) bool { return loginPattern.MatchString(s) }

// AuthorizeURL implements domain.TwitchAuth. Twitch always asks for
// confirmation, so the streamer sees which account is used.
func (c *Client) AuthorizeURL(state string) string {
	return authorizeEndpoint + "?" + url.Values{
		"client_id":     {c.clientID},
		"redirect_uri":  {c.redirectURL},
		"response_type": {"code"},
		"scope":         {loginScope},
		"state":         {state},
		"force_verify":  {"true"},
	}.Encode()
}

// Identify implements domain.TwitchAuth.
func (c *Client) Identify(ctx context.Context, code string) (domain.TwitchUser, error) {
	if code == "" {
		return domain.TwitchUser{}, errors.New("exchange code: empty code")
	}
	if err := ctx.Err(); err != nil {
		return domain.TwitchUser{}, fmt.Errorf("exchange code: %w", err)
	}
	// Once started, the exchange is finished even if the caller has left:
	// otherwise an issued token would stay unknown and could not be revoked.
	// It is never repeated: the code is valid only once.
	token, err := c.requestToken(context.WithoutCancel(ctx), url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {c.redirectURL},
	}, true)
	if err != nil {
		return domain.TwitchUser{}, fmt.Errorf("exchange code: %w", err)
	}
	defer c.revoke(ctx, token.AccessToken)

	var user domain.TwitchUser
	err = c.send(ctx, request{url: usersEndpoint, bearer: token.AccessToken, limit: maxAPIResponse, decode: func(data []byte) (err error) {
		user, err = decodeUser(data)
		return err
	}})
	if err != nil {
		return domain.TwitchUser{}, fmt.Errorf("get user: %w", err)
	}
	return user, nil
}

func decodeUser(data []byte) (domain.TwitchUser, error) {
	var resp struct {
		Data []struct {
			ID    string `json:"id"`
			Login string `json:"login"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &resp) != nil || len(resp.Data) != 1 {
		return domain.TwitchUser{}, errMalformed
	}
	u := resp.Data[0]
	if !userIDPattern.MatchString(u.ID) || !validLogin(u.Login) {
		return domain.TwitchUser{}, errMalformed
	}
	return domain.TwitchUser{ID: u.ID, Login: u.Login}, nil
}

// revoke gives up the streamer's token even if the caller has left. A failure
// does not affect the login: the token has no permissions and is not stored.
func (c *Client) revoke(ctx context.Context, token string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
	defer cancel()
	err := c.send(ctx, request{url: revokeEndpoint, form: url.Values{"client_id": {c.clientID}, "token": {token}}, limit: maxAPIResponse})
	if err != nil {
		c.log.WarnContext(ctx, "user token was not revoked", logging.Event(eventRevokeFailed), logging.Err(err))
	}
}
