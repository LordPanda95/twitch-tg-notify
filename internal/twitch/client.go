// Package twitch reads live streams from Twitch Helix and signs streamers in.
package twitch

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	authorizeEndpoint = "https://id.twitch.tv/oauth2/authorize"
	tokenEndpoint     = "https://id.twitch.tv/oauth2/token" // #nosec G101 -- an address, not a credential
	revokeEndpoint    = "https://id.twitch.tv/oauth2/revoke"
	streamsEndpoint   = "https://api.twitch.tv/helix/streams"
	usersEndpoint     = "https://api.twitch.tv/helix/users"
)

// Log events of the package.
const (
	eventTokenRenewed   = "twitch_token_renewed" // #nosec G101 -- an event name
	eventRequestRetried = "twitch_request_retried"
	eventRevokeFailed   = "twitch_revoke_failed"
)

var (
	_ domain.StreamSource = (*Client)(nil)
	_ domain.TwitchAuth   = (*Client)(nil)
)

// Options configure a Client.
type Options struct {
	ClientID     string
	ClientSecret string
	// RedirectURL is the callback address registered in the Twitch application.
	RedirectURL string
	// Health receives the availability of the Twitch API, it may be nil.
	Health domain.HealthReporter
	Logger *slog.Logger
	Now    func() time.Time
	// Transport replaces the network in tests. Addresses are validated before
	// it is called, so it does not weaken the checks.
	Transport http.RoundTripper
}

// Client is safe for concurrent use.
type Client struct {
	clientID     string
	clientSecret string
	redirectURL  string
	health       domain.HealthReporter
	log          *slog.Logger
	now          func() time.Time
	http         *http.Client
	timeout      time.Duration
	sleep        func(context.Context, time.Duration) error
	token        appToken
}

// New creates a client. It makes no requests.
func New(opts Options) *Client {
	c := &Client{
		clientID:     opts.ClientID,
		clientSecret: opts.ClientSecret,
		redirectURL:  opts.RedirectURL,
		health:       opts.Health,
		log:          opts.Logger,
		now:          opts.Now,
		http: &http.Client{
			Transport: opts.Transport,
			// Redirects are never followed: they could carry secrets to
			// another host, and for previews they mean "not ready".
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		timeout: requestTimeout,
		sleep:   sleep,
		token:   appToken{lock: make(chan struct{}, 1)},
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	c.log = logging.Component(c.log, "twitch")
	if c.now == nil {
		c.now = time.Now
	}
	return c
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
