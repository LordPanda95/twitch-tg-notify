// Package donatty signs streamers in with Donatty, keeps their tokens fresh
// and reads donation goals.
//
// A refresh token can be used only once: using it again revokes the
// connection. The rules that follow from this are in section 6.3 of SPEC.md and
// are implemented in tokens.go.
package donatty

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	defaultAPIURL  = "https://api.donatty.com"
	defaultAuthURL = "https://streamer.donatty.com/oauth/authorize?ngsw-bypass=true"
	scope          = "goals:read profile:read"

	staleAfter = 7 * 24 * time.Hour
)

var (
	_ domain.DonattyAuth = (*Client)(nil)
	_ domain.GoalSource  = (*Client)(nil)
)

// Options configures a Client. Store is required.
type Options struct {
	ClientID     string
	ClientSecret string
	RedirectURL  string
	// MaxConnections limits connected streamers, zero means no limit.
	MaxConnections int

	Store domain.DonattyStore
	// Notifier may be set later with SetNotifier. It is called while the
	// connection is locked, so it must not call the Client.
	Notifier domain.ProfileNotifier
	Health   domain.HealthReporter
	Logger   *slog.Logger
	Now      func() time.Time

	// The rest is for tests. There is no way to replace the whole HTTP client,
	// because its transport guarantees that a token exchange is sent only once.
	APIURL  string
	AuthURL string
	Dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	Sleep   func(ctx context.Context, d time.Duration) error
}

// Client works with the Donatty API.
type Client struct {
	opts Options
	log  *slog.Logger
	http *http.Client

	mu       sync.Mutex
	notifier domain.ProfileNotifier
	locks    map[int64]chan struct{}
}

// New creates a client.
func New(opts Options) *Client {
	if opts.APIURL == "" {
		opts.APIURL = defaultAPIURL
	}
	if opts.AuthURL == "" {
		opts.AuthURL = defaultAuthURL
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Sleep == nil {
		opts.Sleep = sleep
	}
	if opts.Dial == nil {
		opts.Dial = (&net.Dialer{Timeout: connectTimeout}).DialContext
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Client{
		opts:     opts,
		log:      logging.Component(opts.Logger, "donatty"),
		http:     newHTTPClient(opts.Dial),
		notifier: opts.Notifier,
		locks:    make(map[int64]chan struct{}),
	}
}

// SetNotifier sets the notifier after construction.
func (c *Client) SetNotifier(n domain.ProfileNotifier) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.notifier = n
}

// Enabled implements domain.DonattyAuth.
func (c *Client) Enabled() bool { return c.opts.ClientID != "" }

// AuthorizeURL implements domain.DonattyAuth.
func (c *Client) AuthorizeURL(state, codeVerifier string) string {
	challenge := sha256.Sum256([]byte(codeVerifier))
	query := url.Values{
		"response_type":         {"code"},
		"client_id":             {c.opts.ClientID},
		"redirect_uri":          {c.opts.RedirectURL},
		"scope":                 {scope},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}.Encode()
	separator := "?"
	if strings.Contains(c.opts.AuthURL, "?") {
		separator = "&"
	}
	// A space as %20 is understood by every parser, unlike a plus.
	return c.opts.AuthURL + separator + strings.ReplaceAll(query, "+", "%20")
}

// lock makes the caller the only one who changes the connection of a profile.
func (c *Client) lock(ctx context.Context, profileID int64) (unlock func(), err error) {
	c.mu.Lock()
	l, ok := c.locks[profileID]
	if !ok {
		l = make(chan struct{}, 1)
		c.locks[profileID] = l
	}
	c.mu.Unlock()
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
