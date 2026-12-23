package donatty

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/storage"
)

const (
	exchangePath = "/oauth/token"
	revokePath   = "/oauth/revoke"
	streamerPath = "/v1/streamer"
	goalsPath    = "/v1/goals"

	goalBody     = `{"items":[{"id":"g","title":"t","target":{"value":"15000.00","currency":"RUB"},"raised":{"value":"6420.50","currency":"RUB"},"status":"ACTIVE"}],"nextCursor":null}`
	streamerBody = `{"id":"streamer-new","slug":"my_channel","displayName":"My Channel","donatePageUrl":"https://example.com/my_channel"}`
)

// call is a request seen by the fake server.
type call struct {
	path   string
	form   url.Values
	bearer string
}

// env is a client with a fake Donatty and a real database.
type env struct {
	*Client
	store *storage.Store
	logs  *bytes.Buffer

	mu       sync.Mutex
	now      time.Time
	calls    []call
	handlers map[string]http.HandlerFunc
	issued   int
	notices  []int64
	health   []error
	sleeps   []time.Duration
	refuse   int // how many connections to refuse, -1 for all
	dials    int
	onSleep  func()
	conns    int
	// notifyErr fails notices, failed counts them.
	notifyErr error
	failed    int
}

func (e *env) Notify(_ context.Context, id int64, n domain.Notice) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.notifyErr != nil {
		e.failed++
		return e.notifyErr
	}
	if n == domain.NoticeDonattyLost {
		e.notices = append(e.notices, id)
	}
	return nil
}

func (e *env) Report(_ domain.Service, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.health = append(e.health, err)
}

func (e *env) clock() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.now
}

func (e *env) advance(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = e.now.Add(d)
}

func (e *env) count(path string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, c := range e.calls {
		if c.path == path {
			n++
		}
	}
	return n
}

func (e *env) last(path string) call {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range slices.Backward(e.calls) {
		if c.path == path {
			return c
		}
	}
	return call{}
}

func (e *env) handle(path string, h http.HandlerFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.handlers[path] = h
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// sequence uses handlers one by one and then repeats the last one.
func sequence(hs ...http.HandlerFunc) http.HandlerFunc {
	var mu sync.Mutex
	i := 0
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		h := hs[min(i, len(hs)-1)]
		i++
		mu.Unlock()
		h(w, r)
	}
}

func limited(seconds string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", seconds)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"rate_limited"}`)
	}
}

// drop closes the connection without a response after the request was read.
func drop(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func (e *env) issue(w http.ResponseWriter, _ *http.Request) {
	e.mu.Lock()
	e.issued++
	n := e.issued
	e.mu.Unlock()
	_, _ = fmt.Fprintf(w, `{"access_token":"access-%d","token_type":"Bearer","expires_in":3600,"refresh_token":"refresh-%d","scope":"goals:read profile:read"}`, n, n)
}

func (e *env) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	e.mu.Lock()
	e.calls = append(e.calls, call{path: r.URL.Path, form: r.PostForm, bearer: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")})
	h := e.handlers[r.URL.Path]
	e.mu.Unlock()
	h(w, r)
}

func newEnv(t *testing.T, edit ...func(*Options)) *env {
	t.Helper()
	e := &env{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), logs: new(bytes.Buffer)}
	e.handlers = map[string]http.HandlerFunc{
		exchangePath: e.issue, revokePath: reply(200, ""), streamerPath: reply(200, streamerBody), goalsPath: reply(200, goalBody),
	}
	srv := httptest.NewServer(http.HandlerFunc(e.serve))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	store, err := storage.Open(t.Context(), storage.Options{
		Path: filepath.Join(dir, "bot.db"), BackupDir: filepath.Join(dir, "backups"), Key: bytes.Repeat([]byte{7}, 32), Now: e.clock,
	})
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })
	e.store = store

	closed, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	must(t, err)
	refusing := closed.Addr().String()
	must(t, closed.Close())
	opts := Options{
		ClientID: "client", ClientSecret: "app-password", RedirectURL: "https://example.com/oauth/donatty/callback",
		MaxConnections: 10, Store: store, Health: e, Now: e.clock, APIURL: srv.URL,
		Logger: slog.New(slog.NewJSONHandler(e.logs, nil)), // without the cleaning of internal/logging
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			e.mu.Lock()
			e.dials++
			if e.refuse != 0 {
				e.refuse--
				addr = refusing
			}
			e.mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		Sleep: func(ctx context.Context, d time.Duration) error {
			e.mu.Lock()
			e.sleeps = append(e.sleeps, d)
			hook := e.onSleep
			e.mu.Unlock()
			if hook != nil {
				hook()
			}
			return ctx.Err()
		},
	}
	for _, f := range edit {
		f(&opts)
	}
	e.Client = New(opts)
	e.SetNotifier(e)
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t *testing.T, err error, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got error %v, want %v", err, want)
	}
}

func equal[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

func (e *env) profile(t *testing.T) int64 {
	t.Helper()
	must(t, e.store.SaveUser(t.Context(), 1, "user"))
	p, err := e.store.CreateProfile(t.Context(), 1, domain.ProfileLimits{Total: 100, PerUser: 100})
	must(t, err)
	return p.ID
}

// connected creates a profile with a connection whose access token has expired.
func (e *env) connected(t *testing.T) int64 {
	t.Helper()
	id := e.profile(t)
	streamer := "streamer-old" // an account works in one profile only
	if e.conns++; e.conns > 1 {
		streamer = fmt.Sprintf("streamer-old-%d", e.conns)
	}
	must(t, e.store.SaveDonattyConnection(t.Context(), domain.DonattyConnection{
		ProfileID: id, Account: domain.DonattyAccount{StreamerID: streamer, DisplayName: "Old"},
		Tokens: domain.DonattyTokens{Access: "access-old", Refresh: "refresh-old", AccessExpiresAt: e.clock(), RefreshedAt: e.clock()},
	}, 0))
	return id
}

// fresh creates a profile with a valid access token.
func (e *env) fresh(t *testing.T) int64 {
	t.Helper()
	id := e.connected(t)
	_, err := e.store.BeginDonattyRefresh(t.Context(), id)
	must(t, err)
	must(t, e.store.CompleteDonattyRefresh(t.Context(), id, domain.DonattyTokens{
		Access: "access-old", Refresh: "refresh-old", AccessExpiresAt: e.clock().Add(time.Hour), RefreshedAt: e.clock(),
	}))
	return id
}

func (e *env) conn(t *testing.T, id int64) domain.DonattyConnection {
	t.Helper()
	c, err := e.store.DonattyConnection(t.Context(), id)
	must(t, err)
	return c
}

func (e *env) wantState(t *testing.T, id int64, status domain.DonattyStatus, refresh string, notices int) {
	t.Helper()
	c := e.conn(t, id)
	equal(t, "status", c.Status, status)
	equal(t, "refresh token", c.Tokens.Refresh, refresh)
	e.mu.Lock()
	defer e.mu.Unlock()
	equal(t, "notices", len(e.notices), notices)
}

func TestAuthorizeURL(t *testing.T) {
	c := New(Options{ClientID: "client", RedirectURL: "https://example.com/cb"})
	raw := c.AuthorizeURL("some state", "verifier")
	if strings.Contains(raw, "verifier") || strings.Contains(raw, "+") {
		t.Errorf("wrong address %s", raw)
	}
	u, err := url.Parse(raw)
	must(t, err)
	equal(t, "address", u.Scheme+"://"+u.Host+u.Path, "https://streamer.donatty.com/oauth/authorize")
	sum := sha256.Sum256([]byte("verifier"))
	for k, want := range map[string]string{
		"ngsw-bypass": "true", "response_type": "code", "client_id": "client", "redirect_uri": "https://example.com/cb",
		"scope": "goals:read profile:read", "state": "some state", "code_challenge_method": "S256",
		"code_challenge": base64.RawURLEncoding.EncodeToString(sum[:]),
	} {
		equal(t, k, u.Query().Get(k), want)
	}
}

func TestDisabled(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.ClientID = "" })
	id := e.connected(t)
	if e.Enabled() {
		t.Error("must be disabled")
	}
	_, err := e.ActiveGoal(t.Context(), id)
	wantErr(t, err, domain.ErrNotFound)
	_, err = e.Connect(t.Context(), id, "c", "v")
	wantErr(t, err, errNotConfigured)
	must(t, e.Recover(t.Context()))
	must(t, e.RefreshStale(t.Context()))
	wantErr(t, e.Disconnect(t.Context(), id), errNotConfigured)
	_, err = e.store.DonattyConnection(t.Context(), id)
	wantErr(t, err, domain.ErrNotFound)
	equal(t, "requests", len(e.calls), 0)
}

func TestActiveGoal(t *testing.T) {
	e := newEnv(t)
	id := e.connected(t)
	want := domain.Goal{Raised: "6420.50", RaisedCurrency: "RUB", Target: "15000.00", TargetCurrency: "RUB"}
	for range 2 {
		goal, err := e.ActiveGoal(t.Context(), id)
		must(t, err)
		equal(t, "goal", goal, want)
	}
	equal(t, "exchanges", e.count(exchangePath), 1)
	form := e.last(exchangePath).form
	equal(t, "form", form.Encode(), "client_id=client&client_secret=app-password&grant_type=refresh_token&refresh_token=refresh-old")
	equal(t, "token", e.last(goalsPath).bearer, "access-1")
	e.wantState(t, id, domain.DonattyActive, "refresh-1", 0)
	c := e.conn(t, id)
	if !c.Tokens.AccessExpiresAt.Equal(e.clock().Add(time.Hour)) || !c.Tokens.RefreshedAt.Equal(e.clock()) {
		t.Errorf("wrong times %+v", c)
	}
	for _, err := range e.health {
		must(t, err)
	}
	// Shortly before the expiry the token is refreshed again.
	e.advance(59*time.Minute + time.Second)
	_, err := e.ActiveGoal(t.Context(), id)
	must(t, err)
	equal(t, "exchanges", e.count(exchangePath), 2)

	_, err = e.ActiveGoal(t.Context(), 999)
	wantErr(t, err, domain.ErrNotFound)
}

func TestGoalResponses(t *testing.T) {
	money := func(value string) string {
		return `{"items":[{"target":{"value":"100","currency":"USD"},"raised":{"value":` + value + `,"currency":"USD"}}]}`
	}
	for name, tc := range map[string]struct {
		h        http.HandlerFunc
		want     error
		requests int
	}{
		"no goals":      {reply(200, `{"items":[],"nextCursor":null}`), domain.ErrNoGoal, 1},
		"number":        {reply(200, money(`12.5`)), domain.ErrTemporary, 1},
		"exponent":      {reply(200, money(`"1e5"`)), domain.ErrTemporary, 1},
		"negative":      {reply(200, money(`"-5"`)), domain.ErrTemporary, 1},
		"text":          {reply(200, money(`"<b>"`)), domain.ErrTemporary, 1},
		"not json":      {reply(200, `<html>`), domain.ErrTemporary, 1},
		"not found":     {reply(404, ``), domain.ErrTemporary, 1},
		"redirect":      {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, streamerPath, http.StatusFound) }, domain.ErrTemporary, 1},
		"too large":     {reply(200, strings.Repeat(" ", maxBody+1)), domain.ErrTemporary, 4},
		"server error":  {reply(503, ``), domain.ErrTemporary, 4},
		"lost response": {drop, domain.ErrTemporary, 4},
		"recovered":     {sequence(reply(500, ``), drop, reply(200, goalBody)), nil, 3},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id := e.fresh(t)
			e.handle(goalsPath, tc.h)
			_, err := e.ActiveGoal(t.Context(), id)
			wantErr(t, err, tc.want)
			equal(t, "requests", e.count(goalsPath), tc.requests)
			equal(t, "followed redirects", e.count(streamerPath), 0)
			e.wantState(t, id, domain.DonattyActive, "refresh-old", 0)
			if !slices.IsSorted(e.sleeps) || len(e.sleeps) != tc.requests-1 {
				t.Errorf("wrong delays %v", e.sleeps)
			}
		})
	}
}

func TestGoalRateLimit(t *testing.T) {
	for header, want := range map[string]time.Duration{"7": 7 * time.Second, "": time.Minute, "0": time.Second, "99999999999999999": time.Hour} {
		e := newEnv(t)
		id := e.fresh(t)
		e.handle(goalsPath, limited(header))
		_, err := e.ActiveGoal(t.Context(), id)
		var ra *domain.RetryAfterError
		if !errors.As(err, &ra) || ra.After != want {
			t.Errorf("%q: %v", header, err)
		}
		equal(t, "requests", e.count(goalsPath), 1)
		equal(t, "health reports", len(e.health), 0)
	}
}

func TestAccessRefused(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		e := newEnv(t)
		id := e.fresh(t)
		e.handle(goalsPath, sequence(reply(status, ``), reply(200, goalBody)))
		_, err := e.ActiveGoal(t.Context(), id)
		must(t, err)
		equal(t, "exchanges", e.count(exchangePath), 1)
		e.wantState(t, id, domain.DonattyActive, "refresh-1", 0)

		e.handle(goalsPath, reply(status, ``))
		for range 2 {
			_, err = e.ActiveGoal(t.Context(), id)
			wantErr(t, err, domain.ErrReconnectRequired)
		}
		equal(t, "exchanges", e.count(exchangePath), 2)
		equal(t, "goal requests", e.count(goalsPath), 4)
		e.wantState(t, id, domain.DonattyReconnectRequired, "refresh-2", 1)
	}
}

// A new sign-in during a refused request must not be marked as lost.
func TestAccessRefusedDuringReconnect(t *testing.T) {
	e := newEnv(t)
	id := e.fresh(t)
	e.handle(goalsPath, sequence(reply(401, ``), func(w http.ResponseWriter, r *http.Request) {
		if _, err := e.Connect(context.WithoutCancel(r.Context()), id, "code", "verifier"); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	_, err := e.ActiveGoal(t.Context(), id)
	wantErr(t, err, domain.ErrTemporary)
	e.wantState(t, id, domain.DonattyActive, "refresh-2", 0)
}

// The heart of section 6.3: one request reaches Donatty whatever happens to
// the response.
func TestExchangeOutcomeUnknown(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"response lost": drop,
		"cut body": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "500")
			_, _ = io.WriteString(w, `{"access_token":"`)
		},
		"malformed":        reply(200, `{"access_token":"a"`),
		"no refresh token": reply(200, `{"access_token":"a","expires_in":3600}`),
		"server error":     reply(500, `{"error":"invalid_client"}`),
		"bad gateway":      reply(502, `<html>`),
		"unknown refusal":  reply(403, `<html>`),
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, exchangePath, http.StatusTemporaryRedirect)
		},
		"invalid_grant": reply(400, `{"error":"invalid_grant","error_description":"x"}`),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id := e.connected(t)
			e.handle(exchangePath, h)
			for range 3 {
				_, err := e.ActiveGoal(t.Context(), id)
				wantErr(t, err, domain.ErrReconnectRequired)
			}
			equal(t, "exchanges", e.count(exchangePath), 1)
			equal(t, "goal requests", e.count(goalsPath), 0)
			e.wantState(t, id, domain.DonattyReconnectRequired, "refresh-old", 1)
		})
	}
}

// net/http resends requests on reused connections. The exchange must get a
// new one even right after a successful request.
func TestExchangeUsesNewConnection(t *testing.T) {
	e := newEnv(t)
	id := e.fresh(t)
	_, err := e.ActiveGoal(t.Context(), id)
	must(t, err)
	e.advance(2 * time.Hour)
	e.handle(exchangePath, drop)
	_, err = e.ActiveGoal(t.Context(), id)
	wantErr(t, err, domain.ErrReconnectRequired)
	equal(t, "connections", e.dials, 2)
	equal(t, "exchanges", e.count(exchangePath), 1)
	tr := e.http.Transport.(*http.Transport)
	if !tr.DisableKeepAlives || tr.Protocols.HTTP2() || !tr.Protocols.HTTP1() {
		t.Error("the transport may resend requests")
	}
}

func TestExchangeNotSent(t *testing.T) {
	e := newEnv(t)
	id := e.connected(t)
	e.refuse = 2
	_, err := e.ActiveGoal(t.Context(), id)
	must(t, err)
	equal(t, "exchanges", e.count(exchangePath), 1)
	e.wantState(t, id, domain.DonattyActive, "refresh-1", 0)

	e.advance(2 * time.Hour)
	e.refuse, e.dials = -1, 0
	_, err = e.ActiveGoal(t.Context(), id)
	wantErr(t, err, domain.ErrTemporary)
	equal(t, "attempts", e.dials, exchangeAttempts)
	equal(t, "exchanges", e.count(exchangePath), 1)
	e.wantState(t, id, domain.DonattyActive, "refresh-1", 0)
	if e.health[len(e.health)-1] == nil {
		t.Error("the failure is not reported")
	}
}

func TestExchangeTLSFailure(t *testing.T) {
	reached := false
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	srv.StartTLS() // its certificate is not trusted
	defer srv.Close()
	e := newEnv(t, func(o *Options) { o.APIURL = srv.URL })
	id := e.connected(t)
	_, err := e.ActiveGoal(t.Context(), id)
	wantErr(t, err, domain.ErrTemporary)
	equal(t, "attempts", e.dials, exchangeAttempts)
	equal(t, "reached", reached, false)
	e.wantState(t, id, domain.DonattyActive, "refresh-old", 0)
}

func TestExchangeRefusedWithoutUse(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"rate limit":     limited("30"),
		"invalid_client": reply(401, `{"error":"invalid_client"}`),
		"bad request":    reply(400, `{"error":"invalid_request"}`),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id := e.connected(t)
			e.handle(exchangePath, sequence(h, e.issue))
			_, err := e.ActiveGoal(t.Context(), id)
			wantErr(t, err, domain.ErrTemporary)
			var ra *domain.RetryAfterError
			if errors.As(err, &ra) != (name == "rate limit") {
				t.Errorf("wrong error %v", err)
			}
			equal(t, "exchanges", e.count(exchangePath), 1)
			equal(t, "health reports", len(e.health), 0)
			e.wantState(t, id, domain.DonattyActive, "refresh-old", 0)
			_, err = e.ActiveGoal(t.Context(), id)
			must(t, err)
			equal(t, "token", e.last(exchangePath).form.Get("refresh_token"), "refresh-old")
		})
	}
}

func TestConcurrentGoalsExchangeOnce(t *testing.T) {
	for name, make := range map[string]func(*env, *testing.T) int64{"expired": (*env).connected, "refused": (*env).fresh} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id := make(e, t)
			e.handle(goalsPath, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer access-1" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				reply(200, goalBody)(w, r)
			})
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					if _, err := e.ActiveGoal(t.Context(), id); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			equal(t, "exchanges", e.count(exchangePath), 1)
			e.wantState(t, id, domain.DonattyActive, "refresh-1", 0)
		})
	}
}

func TestCancelDuringExchange(t *testing.T) {
	e := newEnv(t)
	id := e.connected(t)
	ctx, cancel := context.WithCancel(t.Context())
	e.handle(exchangePath, func(w http.ResponseWriter, r *http.Request) {
		cancel()
		e.issue(w, r)
	})
	_, err := e.ActiveGoal(ctx, id)
	wantErr(t, err, context.Canceled)
	equal(t, "exchanges", e.count(exchangePath), 1)
	e.wantState(t, id, domain.DonattyActive, "refresh-1", 0)
	_, err = e.ActiveGoal(t.Context(), id)
	must(t, err)
	equal(t, "exchanges", e.count(exchangePath), 1)
}

func TestCancelBeforeExchange(t *testing.T) {
	e := newEnv(t)
	id := e.connected(t)
	ctx, cancel := context.WithCancel(t.Context())
	e.refuse, e.onSleep = -1, cancel
	if _, err := e.ActiveGoal(ctx, id); err == nil {
		t.Fatal("no error")
	}
	equal(t, "attempts", e.dials, 1)
	e.wantState(t, id, domain.DonattyActive, "refresh-old", 0)
}

func TestCancelledGoalIsNotAnOutage(t *testing.T) {
	e := newEnv(t)
	id := e.fresh(t)
	ctx, cancel := context.WithCancel(t.Context())
	e.handle(goalsPath, func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	})
	_, err := e.ActiveGoal(ctx, id)
	wantErr(t, err, context.Canceled)
	equal(t, "health reports", len(e.health), 0)
	equal(t, "requests", e.count(goalsPath), 1)
}

// brokenStore fails to save tokens.
type brokenStore struct {
	domain.DonattyStore
	complete, save int  // failures left
	late           bool // the first failure is reported after a successful write
}

var errDisk = errors.New("disk failure")

func (s *brokenStore) CompleteDonattyRefresh(ctx context.Context, id int64, tokens domain.DonattyTokens) error {
	if s.complete > 0 {
		s.complete--
		if s.late {
			_ = s.DonattyStore.CompleteDonattyRefresh(ctx, id, tokens)
		}
		return errDisk
	}
	return s.DonattyStore.CompleteDonattyRefresh(ctx, id, tokens)
}

func (s *brokenStore) SaveDonattyConnection(ctx context.Context, c domain.DonattyConnection, limit int) error {
	if s.save > 0 {
		s.save--
		return errDisk
	}
	return s.DonattyStore.SaveDonattyConnection(ctx, c, limit)
}

func breakStore(b *brokenStore) func(*Options) {
	return func(o *Options) {
		b.DonattyStore = o.Store
		o.Store = b
	}
}

func TestTokensAreSavedWithRetries(t *testing.T) {
	for _, late := range []bool{false, true} {
		e := newEnv(t, breakStore(&brokenStore{complete: 1, late: late}))
		id := e.connected(t)
		_, err := e.ActiveGoal(t.Context(), id)
		must(t, err)
		equal(t, "revocations", e.count(revokePath), 0)
		e.wantState(t, id, domain.DonattyActive, "refresh-1", 0)
	}
}

func TestRecover(t *testing.T) {
	e := newEnv(t, breakStore(&brokenStore{complete: storeAttempts}))
	id, other := e.connected(t), e.fresh(t)
	_, err := e.ActiveGoal(t.Context(), id)
	wantErr(t, err, domain.ErrTemporary)
	equal(t, "goal requests", e.count(goalsPath), 0)
	e.wantState(t, id, domain.DonattyRefreshing, "refresh-old", 0)
	// The old token must not be sent again.
	_, err = e.ActiveGoal(t.Context(), id)
	wantErr(t, err, domain.ErrTemporary)
	equal(t, "exchanges", e.count(exchangePath), 1)

	for range 2 {
		must(t, e.Recover(t.Context()))
		e.wantState(t, id, domain.DonattyReconnectRequired, "refresh-old", 1)
	}
	equal(t, "notified profile", e.notices[0], id)
	equal(t, "other profile", e.conn(t, other).Status, domain.DonattyActive)
	equal(t, "exchanges", e.count(exchangePath), 1)
}

func TestRefreshStale(t *testing.T) {
	e := newEnv(t)
	lost := e.connected(t)
	e.advance(time.Second)
	limitedID := e.connected(t)
	e.advance(time.Second)
	good := e.connected(t)
	e.advance(staleAfter - time.Hour)
	recent := e.connected(t)
	must(t, e.RefreshStale(t.Context()))
	equal(t, "exchanges", e.count(exchangePath), 0)

	e.advance(2 * time.Hour)
	e.handle(exchangePath, sequence(reply(400, `{"error":"invalid_grant"}`), limited("600"), e.issue))
	wantErr(t, e.RefreshStale(t.Context()), domain.ErrTemporary)
	equal(t, "exchanges", e.count(exchangePath), 3)
	e.wantState(t, lost, domain.DonattyReconnectRequired, "refresh-old", 1)
	e.wantState(t, limitedID, domain.DonattyActive, "refresh-old", 1)
	e.wantState(t, good, domain.DonattyActive, "refresh-1", 1)
	e.wantState(t, recent, domain.DonattyActive, "refresh-old", 1)
	equal(t, "wait", e.sleeps[len(e.sleeps)-1], time.Minute)

	must(t, e.RefreshStale(t.Context()))
	equal(t, "exchanges", e.count(exchangePath), 4)
}

func TestConnect(t *testing.T) {
	e := newEnv(t)
	id := e.profile(t)
	e.refuse = 1
	e.handle(streamerPath, sequence(reply(503, ``), limited("2"), reply(200, streamerBody)))
	account, err := e.Connect(t.Context(), id, "login-code", "login-verifier")
	must(t, err)
	equal(t, "account", account, domain.DonattyAccount{StreamerID: "streamer-new", DisplayName: "My Channel", DonatePageURL: "https://example.com/my_channel"})
	equal(t, "form", e.last(exchangePath).form.Encode(), "client_id=client&client_secret=app-password&code=login-code&code_verifier=login-verifier"+
		"&grant_type=authorization_code&redirect_uri=https%3A%2F%2Fexample.com%2Foauth%2Fdonatty%2Fcallback")
	equal(t, "exchanges", e.count(exchangePath), 1)
	equal(t, "revocations", e.count(revokePath), 0)
	equal(t, "stored account", e.conn(t, id).Account, account)
	e.wantState(t, id, domain.DonattyActive, "refresh-1", 0)
}

func TestConnectReplaces(t *testing.T) {
	e := newEnv(t)
	id := e.connected(t)
	_, err := e.Connect(t.Context(), id, "c", "v")
	must(t, err)
	equal(t, "revoked", e.last(revokePath).form.Get("token"), "refresh-old")
	// The same account again: revoking the old token would break the new one.
	_, err = e.Connect(t.Context(), id, "c", "v")
	must(t, err)
	equal(t, "revocations", e.count(revokePath), 1)
	e.wantState(t, id, domain.DonattyActive, "refresh-2", 0)
}

func TestConnectFinishesAfterCancel(t *testing.T) {
	e := newEnv(t)
	id := e.profile(t)
	ctx, cancel := context.WithCancel(t.Context())
	e.handle(exchangePath, func(w http.ResponseWriter, r *http.Request) {
		cancel()
		e.issue(w, r)
	})
	_, err := e.Connect(ctx, id, "c", "v")
	must(t, err)
	e.wantState(t, id, domain.DonattyActive, "refresh-1", 0)
}

func TestConnectFailures(t *testing.T) {
	refused := reply(400, `{"error":"invalid_grant"}`)
	sameAccount := strings.Replace(streamerBody, "streamer-new", "streamer-old", 1)
	for name, tc := range map[string]struct {
		token, streamer http.HandlerFunc
		broken          int
		old             bool
		temporary       bool
		revoked         int
	}{
		"code refused":                {token: refused},
		"code refused, connected":     {token: refused, old: true},
		"response lost":               {token: drop, temporary: true},
		"wrong application":           {token: reply(401, `{"error":"invalid_client"}`), temporary: true},
		"rate limit":                  {token: limited("1"), temporary: true},
		"no account":                  {streamer: reply(500, ``), temporary: true},
		"empty account":               {streamer: reply(200, `{}`), temporary: true},
		"no account, connected":       {streamer: reply(500, ``), old: true, temporary: true},
		"not saved":                   {broken: 9},
		"not saved, same account":     {streamer: reply(200, sameAccount), broken: 9, old: true},
		"not saved, another account":  {broken: 9, old: true},
		"saved after several retries": {broken: 2, revoked: -1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, breakStore(&brokenStore{save: tc.broken}))
			id := e.profile(t)
			if tc.old {
				id = e.connected(t)
			}
			if tc.token != nil {
				e.handle(exchangePath, tc.token)
			}
			if tc.streamer != nil {
				e.handle(streamerPath, tc.streamer)
			}
			_, err := e.Connect(t.Context(), id, "c", "v")
			equal(t, "exchanges", e.count(exchangePath), 1)
			if tc.revoked < 0 {
				must(t, err)
				equal(t, "revocations", e.count(revokePath), 0)
				return
			}
			if err == nil || errors.Is(err, domain.ErrTemporary) != tc.temporary || errors.Is(err, domain.ErrReconnectRequired) {
				t.Errorf("wrong error %v", err)
			}
			equal(t, "revocations", e.count(revokePath), tc.revoked)
			if tc.revoked > 0 {
				equal(t, "revoked", e.last(revokePath).form.Get("token"), "refresh-1")
			}
			if tc.old {
				e.wantState(t, id, domain.DonattyActive, "refresh-old", 0)
			} else if _, err := e.store.DonattyConnection(t.Context(), id); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("connection was saved: %v", err)
			}
		})
	}
}

func TestConnectLimit(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.MaxConnections = 1 })
	id, other := e.profile(t), e.profile(t)
	// The last slot is taken while the streamer is signing in.
	e.handle(streamerPath, func(w http.ResponseWriter, r *http.Request) {
		err := e.store.SaveDonattyConnection(context.WithoutCancel(r.Context()), domain.DonattyConnection{ProfileID: other}, 1)
		if err != nil {
			t.Error(err)
		}
		reply(200, streamerBody)(w, r)
	})
	_, err := e.Connect(t.Context(), id, "c", "v")
	wantErr(t, err, domain.ErrDonattyLimit)
	equal(t, "revoked", e.last(revokePath).form.Get("token"), "refresh-1")
	_, err = e.Connect(t.Context(), id, "c", "v")
	wantErr(t, err, domain.ErrDonattyLimit)
	equal(t, "exchanges", e.count(exchangePath), 1)
}

func TestConnectAccountOfAnotherProfile(t *testing.T) {
	e := newEnv(t)
	e.handle(streamerPath, reply(200, strings.Replace(streamerBody, "streamer-new", "streamer-old", 1)))
	first, second := e.connected(t), e.profile(t)
	_, err := e.Connect(t.Context(), second, "c", "v")
	wantErr(t, err, domain.ErrDonattyAccountUsed)
	// Revoking would break the connection of the first profile.
	equal(t, "revocations", e.count(revokePath), 0)
	e.wantState(t, first, domain.DonattyActive, "refresh-old", 0)

	// A lost connection does not hold the account.
	_, err = e.store.RequireDonattyReconnect(t.Context(), first)
	must(t, err)
	_, err = e.Connect(t.Context(), second, "c", "v")
	must(t, err)
	e.wantState(t, second, domain.DonattyActive, "refresh-2", 0)
	_, err = e.store.DonattyConnection(t.Context(), first)
	wantErr(t, err, domain.ErrNotFound)
}

func TestNoticeIsRepeatedUntilDelivered(t *testing.T) {
	e := newEnv(t)
	id := e.connected(t)
	e.handle(exchangePath, reply(400, `{"error":"invalid_grant"}`))
	e.notifyErr = domain.ErrTemporary
	_, err := e.ActiveGoal(t.Context(), id)
	wantErr(t, err, domain.ErrReconnectRequired)
	must(t, e.Recover(t.Context()))
	equal(t, "failed notices", e.failed, 2)
	e.notifyErr = nil
	for range 2 {
		must(t, e.Recover(t.Context()))
		e.wantState(t, id, domain.DonattyReconnectRequired, "refresh-old", 1)
	}
}

func TestDonatePageURL(t *testing.T) {
	for link, want := range map[string]string{
		"https://example.com/a": "https://example.com/a", "http://example.com": "", "javascript:alert(1)": "", "tg://x": "",
		"https://u:p@example.com": "", "https://": "", "": "", "https://example.com/" + strings.Repeat("a", 2048): "",
	} {
		equal(t, link, safeURL(link), want)
	}
}

func TestDisconnect(t *testing.T) {
	for name, tc := range map[string]struct {
		h        http.HandlerFunc
		failed   bool
		requests int
	}{
		"revoked":     {reply(200, ``), false, 1},
		"after retry": {sequence(drop, reply(503, ``), reply(200, ``)), false, 3},
		"unavailable": {reply(503, ``), true, 4},
		"refused":     {reply(401, `{"error":"invalid_client"}`), true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id := e.connected(t)
			e.handle(revokePath, tc.h)
			err := e.Disconnect(t.Context(), id)
			equal(t, "failed", err != nil, tc.failed)
			equal(t, "requests", e.count(revokePath), tc.requests)
			equal(t, "form", e.last(revokePath).form.Encode(), "client_id=client&client_secret=app-password&token=refresh-old&token_type_hint=refresh_token")
			_, err = e.store.DonattyConnection(t.Context(), id)
			wantErr(t, err, domain.ErrNotFound)
			wantErr(t, e.Disconnect(t.Context(), id), domain.ErrNotFound)
		})
	}
}

// undecryptable imitates a store opened with another encryption key.
type undecryptable struct{ domain.DonattyStore }

func (s undecryptable) DonattyConnection(ctx context.Context, id int64) (domain.DonattyConnection, error) {
	c, err := s.DonattyStore.DonattyConnection(ctx, id)
	c.Tokens, c.Status = domain.DonattyTokens{}, domain.DonattyReconnectRequired
	return c, err
}

func (s undecryptable) BeginDonattyRefresh(context.Context, int64) (domain.DonattyConnection, error) {
	return domain.DonattyConnection{}, domain.ErrReconnectRequired
}

func TestLostEncryptionKey(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Store = undecryptable{o.Store} })
	id := e.fresh(t)
	for range 2 {
		_, err := e.ActiveGoal(t.Context(), id)
		wantErr(t, err, domain.ErrReconnectRequired)
	}
	e.wantState(t, id, domain.DonattyReconnectRequired, "refresh-old", 1)
	if e.Disconnect(t.Context(), id) == nil {
		t.Error("access was not revoked, but there is no error")
	}
	equal(t, "requests", len(e.calls), 0)
}

func TestNoSecretsInErrorsAndLogs(t *testing.T) {
	const leak = "remote-secret-text"
	bad := []http.HandlerFunc{
		drop, reply(500, leak), reply(400, `{"error":"`+leak+`","error_description":"`+leak+`"}`), reply(200, leak),
		reply(401, `{"error":"invalid_client","error_description":"`+leak+`"}`), limited("9"),
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://example.com/"+leak)
			w.WriteHeader(http.StatusFound)
		},
	}
	for _, h := range bad {
		for _, path := range []string{exchangePath, goalsPath, streamerPath, revokePath} {
			for _, refuse := range []int{0, -1} {
				e := newEnv(t)
				id := e.connected(t)
				e.handle(path, h)
				e.refuse = refuse
				_, err1 := e.ActiveGoal(t.Context(), id)
				_, err2 := e.Connect(t.Context(), id, "login-code", "login-verifier")
				err3 := e.Disconnect(t.Context(), id)
				text := fmt.Sprint(err1, err2, err3, e.logs)
				for _, secret := range []string{leak, "access-", "refresh-", "login-", "app-password", "http://", "https://", "My Channel"} {
					if strings.Contains(text, secret) {
						t.Fatalf("%s leaked in %s", secret, text)
					}
				}
				if !strings.Contains(e.logs.String(), `"component":"donatty","event":"donatty_`) {
					t.Fatalf("wrong logs: %s", e.logs)
				}
			}
		}
	}
}
