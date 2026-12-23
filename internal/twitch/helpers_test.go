package twitch

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const (
	testSecret    = "app-secret-value"
	testCode      = "login-code-value"
	testUserToken = "user-token-value"
	remoteText    = "text-from-remote"
)

var testNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// call is a request seen by the fake Twitch.
type call struct {
	path   string // host and path
	method string
	query  url.Values
	form   url.Values
	header http.Header
}

// fake is a Twitch replacement. Handlers are keyed by host and path.
type fake struct {
	t        *testing.T
	client   *Client
	network  *http.Transport
	handlers map[string]http.HandlerFunc

	mu      sync.Mutex
	calls   []call
	slept   []time.Duration
	reports []error
	tokens  int
	now     time.Time
	logs    bytes.Buffer
}

// rewrite sends every request to the test server, keeping the original host.
type rewrite struct {
	target string
	base   *http.Transport
}

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		return nil, fmt.Errorf("request without TLS")
	}
	out := req.Clone(req.Context())
	out.Host = req.URL.Host
	out.URL.Scheme = "http"
	out.URL.Host = r.target
	return r.base.RoundTrip(out)
}

func (f *fake) Report(service domain.Service, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if service != domain.ServiceTwitch {
		f.t.Errorf("report for %q", service)
	}
	f.reports = append(f.reports, err)
}

func (f *fake) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logs.Write(p)
}

func (f *fake) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fake) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func (f *fake) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.path == path {
			n++
		}
	}
	return n
}

func (f *fake) last(path string) call {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range slices.Backward(f.calls) {
		if c.path == path {
			return c
		}
	}
	f.t.Fatalf("no request to %s", path)
	return call{}
}

const (
	pathToken   = "id.twitch.tv/oauth2/token" // #nosec G101 -- an address
	pathRevoke  = "id.twitch.tv/oauth2/revoke"
	pathStreams = "api.twitch.tv/helix/streams"
	pathUsers   = "api.twitch.tv/helix/users"
	pathPreview = "static-cdn.jtvnw.net/previews-ttv/live_user_my_channel-1280x720.jpg"
)

func newFake(t *testing.T) *fake {
	t.Helper()
	f := &fake{t: t, now: testNow, network: &http.Transport{}, handlers: map[string]http.HandlerFunc{}}
	f.handlers[pathToken] = func(w http.ResponseWriter, r *http.Request) {
		if r.PostForm.Get("grant_type") == "authorization_code" {
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":14000,"token_type":"bearer"}`, testUserToken)
			return
		}
		f.mu.Lock()
		f.tokens++
		n := f.tokens
		f.mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"access_token":"app-token-%d","expires_in":3600,"token_type":"bearer"}`, n)
	}
	f.handlers[pathStreams] = f.allLive
	f.handlers[pathUsers] = reply(200, `{"data":[{"id":"1001","login":"my_channel","display_name":"My_Channel"}]}`)
	f.handlers[pathRevoke] = reply(200, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		path := r.Host + r.URL.Path
		f.mu.Lock()
		f.calls = append(f.calls, call{path: path, method: r.Method, query: r.URL.Query(), form: r.PostForm, header: r.Header})
		h := f.handlers[path]
		f.mu.Unlock()
		if h == nil {
			t.Errorf("unexpected request to %s", path)
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(f.network.CloseIdleConnections)
	f.client = New(Options{
		ClientID:     "client-id",
		ClientSecret: testSecret,
		RedirectURL:  "https://bot.example.com/oauth/twitch/callback",
		Health:       f,
		Logger:       slog.New(slog.NewJSONHandler(f, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now:          f.clock,
		Transport:    rewrite{target: strings.TrimPrefix(srv.URL, "http://"), base: f.network},
	})
	f.client.sleep = func(ctx context.Context, d time.Duration) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.slept = append(f.slept, d)
		f.now = f.now.Add(d)
		return ctx.Err()
	}
	t.Cleanup(func() { f.checkSecrets("logs", f.logs.String()) })
	return f
}

// checkSecrets fails the test if text contains secrets, addresses or remote data.
func (f *fake) checkSecrets(where, text string) {
	f.t.Helper()
	for _, s := range []string{testSecret, testCode, testUserToken, "app-token", remoteText, "://", "client_id", "user_id"} {
		if strings.Contains(text, s) {
			f.t.Errorf("%s contain %q: %s", where, s, text)
		}
	}
}

func (f *fake) checkError(err error) {
	f.t.Helper()
	if err == nil {
		f.t.Fatal("expected an error")
	}
	f.checkSecrets("errors", err.Error())
}

// checkHealth compares the reported results: true is a success.
func (f *fake) checkHealth(want ...bool) {
	f.t.Helper()
	got := []bool{}
	for _, err := range f.reports {
		got = append(got, err == nil)
	}
	if !slices.Equal(got, append([]bool{}, want...)) {
		f.t.Errorf("health reports %v, want %v", f.reports, want)
	}
}

func (f *fake) allLive(w http.ResponseWriter, r *http.Request) {
	var items []string
	for _, id := range r.URL.Query()["user_id"] {
		items = append(items, streamJSON(id, "live"))
	}
	_, _ = fmt.Fprintf(w, `{"data":[%s],"pagination":{}}`, strings.Join(items, ","))
}

func streamJSON(userID, kind string) string {
	return fmt.Sprintf(`{"id":"9%s","user_id":%q,"user_login":"my_channel","user_name":"My Channel","game_name":"Chess","type":%q,`+
		`"title":"Hello","started_at":"2026-01-02T03:00:00Z","thumbnail_url":"https://static-cdn.jtvnw.net/x-{width}x{height}.jpg"}`, userID, userID, kind)
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// sequence answers with each handler in turn and repeats the last one.
func sequence(handlers ...http.HandlerFunc) http.HandlerFunc {
	var mu sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		h := handlers[0]
		if len(handlers) > 1 {
			handlers = handlers[1:]
		}
		mu.Unlock()
		h(w, r)
	}
}

func dropConnection(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
