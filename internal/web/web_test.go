package web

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
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
	"github.com/LordPanda95/twitch-tg-notify/internal/storage"
)

const (
	owner     = int64(1001)
	admin     = int64(1002)
	publicURL = "https://bot.example.com"
	secret    = "provider-secret-code"
	injection = "' OR 1=1 --"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fakeTwitch struct {
	calls    []string
	identify func(ctx context.Context, code string) (domain.TwitchUser, error)
}

func (*fakeTwitch) AuthorizeURL(state string) string {
	return "https://id.twitch.tv/oauth2/authorize?" + url.Values{"state": {state}}.Encode()
}

func (f *fakeTwitch) Identify(ctx context.Context, code string) (domain.TwitchUser, error) {
	f.calls = append(f.calls, code)
	return f.identify(ctx, code)
}

type fakeDonatty struct {
	disabled bool
	started  string // verifier of the last AuthorizeURL
	calls    []string
	verifier string
	account  domain.DonattyAccount
	err      error
}

func (f *fakeDonatty) Enabled() bool { return !f.disabled }

func (f *fakeDonatty) AuthorizeURL(state, verifier string) string {
	f.started = verifier
	return "https://streamer.donatty.com/oauth/authorize?" + url.Values{"state": {state}}.Encode()
}

func (f *fakeDonatty) Connect(_ context.Context, _ int64, code, verifier string) (domain.DonattyAccount, error) {
	f.calls, f.verifier = append(f.calls, code), verifier
	return f.account, f.err
}

func (*fakeDonatty) Disconnect(context.Context, int64) error { return nil }

type fakeEvents struct {
	connected []domain.Login
	twitch    domain.TwitchUser
	donatty   domain.DonattyAccount
	failures  []domain.LoginFailure
	ctxErr    error
	err       error
}

func (f *fakeEvents) TwitchConnected(ctx context.Context, l domain.Login, u domain.TwitchUser) error {
	f.connected, f.twitch, f.ctxErr = append(f.connected, l), u, ctx.Err()
	return f.err
}

func (f *fakeEvents) DonattyConnected(ctx context.Context, l domain.Login, a domain.DonattyAccount) error {
	f.connected, f.donatty, f.ctxErr = append(f.connected, l), a, ctx.Err()
	return f.err
}

func (f *fakeEvents) LoginFailed(ctx context.Context, _ domain.Login, reason domain.LoginFailure) {
	f.failures, f.ctxErr = append(f.failures, reason), ctx.Err()
}

type fixture struct {
	t       *testing.T
	store   *storage.Store
	clock   *clock
	twitch  *fakeTwitch
	donatty *fakeDonatty
	events  *fakeEvents
	logs    *syncBuffer
	srv     *Server
	profile int64
	https   *httptest.Server
	secrets []string
}

func newFixture(t *testing.T, change ...func(*Options)) *fixture {
	t.Helper()
	f := &fixture{
		t: t, clock: &clock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}, logs: &syncBuffer{}, events: &fakeEvents{},
		twitch: &fakeTwitch{identify: func(context.Context, string) (domain.TwitchUser, error) {
			return domain.TwitchUser{ID: "42", Login: "my_channel"}, nil
		}},
		donatty: &fakeDonatty{account: domain.DonattyAccount{StreamerID: "s1", DisplayName: "My Donatty"}},
	}
	dir := t.TempDir()
	var err error
	f.store, err = storage.Open(t.Context(), storage.Options{
		Path: filepath.Join(dir, "bot.db"), BackupDir: filepath.Join(dir, "backups"), Key: make([]byte, 32), Now: f.clock.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	for _, id := range []int64{owner, admin} {
		if err := f.store.SaveUser(t.Context(), id, "user"); err != nil {
			t.Fatal(err)
		}
	}
	p, err := f.store.CreateProfile(t.Context(), owner, domain.ProfileLimits{Total: 10, PerUser: 5})
	if err != nil {
		t.Fatal(err)
	}
	f.profile = p.ID
	opts := Options{
		PublicURL: publicURL, Listen: "127.0.0.1:0",
		BotUsername: func(context.Context) (string, error) { return "example_bot", nil },
		Logins:      f.store, Profiles: f.store, Members: f.store,
		Twitch: f.twitch, Donatty: f.donatty, Events: f.events,
		Logger: logging.New(f.logs, slog.LevelDebug, "json"),
	}
	for _, c := range change {
		c(&opts)
	}
	f.srv = New(opts)
	f.srv.now = f.clock.now
	f.https = httptest.NewTLSServer(f.srv.Handler())
	t.Cleanup(f.https.Close)
	return f
}

// link creates a sign-in the way the menu does.
func (f *fixture) link(provider domain.Provider, user int64) string {
	f.t.Helper()
	code := domain.NewCode()
	f.secrets = append(f.secrets, code)
	err := f.store.CreateLogin(f.t.Context(), domain.HashCode(code), domain.Login{
		Provider: provider, ProfileID: f.profile, TelegramID: user, ExpiresAt: f.clock.now().Add(30 * time.Minute),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return code
}

// browser has its own cookies and does not follow redirects.
func (f *fixture) browser() *http.Client {
	f.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return &http.Client{
		Transport: f.https.Client().Transport, Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type response struct {
	*http.Response
	text string
}

func (f *fixture) do(c *http.Client, method, path string, header ...string) response {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), method, f.https.URL+path, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := c.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return response{res, string(body)}
}

// press presses Continue and returns the state sent to the service.
func (f *fixture) press(c *http.Client, code string) string {
	f.t.Helper()
	res := f.do(c, "POST", "/connect/"+code)
	if res.StatusCode != http.StatusSeeOther {
		f.t.Fatalf("continue: status %d", res.StatusCode)
	}
	u, err := res.Location()
	if err != nil {
		f.t.Fatal(err)
	}
	state := u.Query().Get("state")
	f.secrets = append(f.secrets, state)
	for _, c := range res.Cookies() {
		f.secrets = append(f.secrets, c.Value)
	}
	return state
}

func callbackPath(provider domain.Provider, kv ...string) string {
	q := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		q.Add(kv[i], kv[i+1])
	}
	return "/oauth/" + string(provider) + "/callback?" + q.Encode()
}

func (f *fixture) want(res response, status int, texts ...string) {
	f.t.Helper()
	if res.StatusCode != status {
		f.t.Errorf("status %d, want %d", res.StatusCode, status)
	}
	for _, text := range texts {
		if !strings.Contains(res.text, text) {
			f.t.Errorf("no %q in the page:\n%s", text, res.text)
		}
	}
}

func (f *fixture) wantNoExchange() {
	f.t.Helper()
	if len(f.twitch.calls)+len(f.donatty.calls) != 0 {
		f.t.Error("the code was exchanged")
	}
	if len(f.events.connected) != 0 {
		f.t.Error("the account was connected")
	}
}

func (f *fixture) wantFailures(want ...domain.LoginFailure) {
	f.t.Helper()
	if fmt.Sprint(f.events.failures) != fmt.Sprint(want) {
		f.t.Errorf("failures %v, want %v", f.events.failures, want)
	}
}

func TestTwitchLogin(t *testing.T) {
	f := newFixture(t)
	code, c := f.link(domain.ProviderTwitch, owner), f.browser()
	// Previews and repeated visits do not use up the link.
	for range 20 {
		f.want(f.do(f.browser(), "GET", "/connect/"+code), http.StatusOK, "Twitch", "Новый профиль", "Продолжить", "ID и ник")
		f.want(f.do(f.browser(), "HEAD", "/connect/"+code), http.StatusOK)
	}
	state := f.press(c, code)
	res := f.do(c, "GET", callbackPath(domain.ProviderTwitch, "code", secret, "state", state, "scope", ""))
	f.want(res, http.StatusOK, "Twitch подключён", "Новый профиль", "my_channel", `href="https://t.me/example_bot"`, "Вернуться в Telegram")
	if len(f.twitch.calls) != 1 || f.twitch.calls[0] != secret {
		t.Error("wrong exchange")
	}
	if len(f.events.connected) != 1 || f.events.connected[0].ProfileID != f.profile || f.events.twitch.ID != "42" {
		t.Errorf("wrong event: %+v", f.events.connected)
	}
	f.wantFailures()

	// The state and the link are one-time.
	f.want(f.do(c, "GET", callbackPath(domain.ProviderTwitch, "code", secret, "state", state)), http.StatusNotFound)
	f.want(f.do(c, "GET", "/connect/"+code), http.StatusNotFound)
	f.want(f.do(c, "POST", "/connect/"+code), http.StatusNotFound)
	if len(f.twitch.calls) != 1 {
		t.Error("a repeated state was exchanged")
	}
}

func TestDonattyLogin(t *testing.T) {
	f := newFixture(t)
	if err := f.store.SetTwitch(t.Context(), f.profile, domain.TwitchUser{ID: "42", Login: "my_channel"}); err != nil {
		t.Fatal(err)
	}
	code, c := f.link(domain.ProviderDonatty, owner), f.browser()
	f.want(f.do(c, "GET", "/connect/"+code), http.StatusOK, "Donatty", "my_channel", "цели", "недоступны")
	state := f.press(c, code)
	res := f.do(c, "GET", callbackPath(domain.ProviderDonatty, "code", secret, "state", state))
	f.want(res, http.StatusOK, "Donatty подключён", "my_channel", "My Donatty")
	if f.donatty.verifier == "" || f.donatty.verifier != f.donatty.started {
		t.Error("the PKCE verifier was lost")
	}
	if len(f.events.connected) != 1 || f.events.connected[0].CodeVerifier != "" || f.events.donatty.StreamerID != "s1" {
		t.Error("wrong event")
	}
}

func TestParallelTabs(t *testing.T) {
	f := newFixture(t)
	c := f.browser()
	twitch := f.press(c, f.link(domain.ProviderTwitch, owner))
	donatty := f.press(c, f.link(domain.ProviderDonatty, owner))
	f.want(f.do(c, "GET", callbackPath(domain.ProviderTwitch, "code", secret, "state", twitch)), http.StatusOK)
	f.want(f.do(c, "GET", callbackPath(domain.ProviderDonatty, "code", secret, "state", donatty)), http.StatusOK)
}

func TestPressAgainReplacesState(t *testing.T) {
	f := newFixture(t)
	code, c := f.link(domain.ProviderTwitch, owner), f.browser()
	first, second := f.press(c, code), f.press(c, code)
	f.want(f.do(c, "GET", callbackPath(domain.ProviderTwitch, "code", secret, "state", first)), http.StatusNotFound)
	f.wantNoExchange()
	f.want(f.do(c, "GET", callbackPath(domain.ProviderTwitch, "code", secret, "state", second)), http.StatusOK)
}

func TestCookie(t *testing.T) {
	f := newFixture(t)
	res := f.do(f.browser(), "POST", "/connect/"+f.link(domain.ProviderTwitch, owner))
	if len(res.Cookies()) != 1 {
		t.Fatalf("%d cookies", len(res.Cookies()))
	}
	c := res.Cookies()[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/oauth/" || c.MaxAge != 1800 ||
		c.Domain != "" || !strings.HasPrefix(c.Name, "__Secure-") || len(c.Value) != 43 {
		t.Errorf("wrong attributes of cookie %s: %+v", c.Name, c)
	}
	if strings.Contains(res.Header.Get("Location"), c.Value) {
		t.Error("the cookie value is sent to the service")
	}
}

func TestRejectedState(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		text    string
		prepare func(f *fixture, c *http.Client, state string) (*http.Client, string)
	}{
		"foreign":   {http.StatusNotFound, "не действует", func(_ *fixture, c *http.Client, _ string) (*http.Client, string) { return c, domain.NewCode() }},
		"injection": {http.StatusNotFound, "не действует", func(_ *fixture, c *http.Client, _ string) (*http.Client, string) { return c, injection }},
		"expired": {http.StatusGone, "устарела", func(f *fixture, c *http.Client, state string) (*http.Client, string) {
			f.clock.advance(30 * time.Minute)
			return c, state
		}},
		"other browser": {http.StatusForbidden, "другом браузере", func(f *fixture, _ *http.Client, state string) (*http.Client, string) {
			return f.browser(), state
		}},
		"wrong cookie": {http.StatusForbidden, "другом браузере", func(f *fixture, _ *http.Client, state string) (*http.Client, string) {
			c := f.browser()
			u, _ := url.Parse(f.https.URL + "/oauth/")
			c.Jar.SetCookies(u, []*http.Cookie{{Name: cookieName(state), Value: domain.NewCode(), Path: "/oauth/",
				Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}})
			return c, state
		}},
	} {
		for _, param := range []string{"code", "error"} {
			t.Run(name+" "+param, func(t *testing.T) {
				f := newFixture(t)
				c := f.browser()
				c, state := tc.prepare(f, c, f.press(c, f.link(domain.ProviderTwitch, owner)))
				f.want(f.do(c, "GET", callbackPath(domain.ProviderTwitch, param, "access_denied", "state", state)), tc.status, tc.text)
				f.wantNoExchange()
				f.wantFailures()
			})
		}
	}
}

// strictLogins fails the test if a malformed request reaches the store.
type strictLogins struct {
	domain.LoginStore
	t *testing.T
}

func (s strictLogins) FinishLogin(context.Context, string, string) (domain.Login, error) {
	s.t.Error("the store was used")
	return domain.Login{}, domain.ErrNotFound
}

func TestMalformedCallback(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.Logins = strictLogins{o.Logins, t} })
	state := domain.NewCode()
	for name, query := range map[string]string{
		"nothing":         "",
		"no state":        "code=a",
		"no code":         "state=" + state,
		"empty state":     "code=a&state=",
		"empty code":      "code=&state=" + state,
		"empty error":     "error=&state=" + state,
		"repeated state":  "code=a&state=" + state + "&state=" + state,
		"repeated code":   "code=a&code=b&state=" + state,
		"repeated error":  "error=a&error=b&state=" + state,
		"code and error":  "code=a&error=b&state=" + state,
		"long code":       "code=" + strings.Repeat("a", maxCodeLen+1) + "&state=" + state,
		"long state":      "code=a&state=" + strings.Repeat("a", maxStateLen+1),
		"long error":      "state=" + state + "&error=" + strings.Repeat("a", maxStateLen+1),
		"broken encoding": "code=%zz&state=" + state,
		"semicolon":       "code=a;state=" + state,
	} {
		for _, provider := range []domain.Provider{domain.ProviderTwitch, domain.ProviderDonatty} {
			t.Run(name+" "+string(provider), func(*testing.T) {
				f.want(f.do(f.browser(), "GET", "/oauth/"+string(provider)+"/callback?"+query), http.StatusBadRequest, "Неверный адрес")
			})
		}
	}
	f.wantNoExchange()
	f.wantFailures()
}

func TestInjection(t *testing.T) {
	f := newFixture(t)
	c := f.browser()
	code := f.link(domain.ProviderTwitch, owner)
	for _, method := range []string{"GET", "POST"} {
		f.want(f.do(c, method, "/connect/"+url.PathEscape(injection)), http.StatusNotFound)
		f.want(f.do(c, method, "/connect/"+strings.Repeat("a", maxLinkLen+1)), http.StatusBadRequest)
	}
	state := f.press(c, code)
	f.want(f.do(c, "GET", callbackPath(domain.ProviderTwitch, "code", injection, "state", state)), http.StatusOK)
	if len(f.twitch.calls) != 1 || f.twitch.calls[0] != injection {
		t.Error("the code must be passed as is")
	}
}

func TestServiceErrors(t *testing.T) {
	broken := errors.New("bad code")
	for name, tc := range map[string]struct {
		provider domain.Provider
		param    string
		value    string
		err      error
		status   int
		reason   domain.LoginFailure
		texts    []string
	}{
		"twitch denied":     {domain.ProviderTwitch, "error", "access_denied", nil, 200, domain.LoginDenied, []string{"не разрешён"}},
		"donatty denied":    {domain.ProviderDonatty, "error", "access_denied", nil, 200, domain.LoginDenied, []string{"лимит", "вручную"}},
		"other error":       {domain.ProviderTwitch, "error", "server_error", nil, 503, domain.LoginUnavailable, []string{"недоступен"}},
		"twitch temporary":  {domain.ProviderTwitch, "code", secret, fmt.Errorf("x: %w", domain.ErrTemporary), 503, domain.LoginUnavailable, []string{"недоступен"}},
		"twitch timeout":    {domain.ProviderTwitch, "code", secret, context.DeadlineExceeded, 503, domain.LoginUnavailable, nil},
		"twitch invalid":    {domain.ProviderTwitch, "code", secret, broken, 502, domain.LoginInvalid, []string{"не подтвердил"}},
		"donatty limit":     {domain.ProviderDonatty, "code", secret, fmt.Errorf("x: %w", domain.ErrDonattyLimit), 409, domain.LoginLimit, []string{"лимит", "вручную"}},
		"donatty used":      {domain.ProviderDonatty, "code", secret, domain.ErrDonattyAccountUsed, 409, domain.LoginAccountUsed, []string{"другом профиле", "вручную"}},
		"donatty lost":      {domain.ProviderDonatty, "code", secret, domain.ErrOutcomeUnknown, 503, domain.LoginUnavailable, []string{"вручную"}},
		"donatty invalid":   {domain.ProviderDonatty, "code", secret, broken, 502, domain.LoginInvalid, []string{"вручную"}},
		"html in the error": {domain.ProviderTwitch, "error", "<script>x</script>", nil, 503, domain.LoginUnavailable, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.donatty.err = tc.err
			f.twitch.identify = func(context.Context, string) (domain.TwitchUser, error) { return domain.TwitchUser{}, tc.err }
			c := f.browser()
			state := f.press(c, f.link(tc.provider, owner))
			res := f.do(c, "GET", callbackPath(tc.provider, tc.param, tc.value, "state", state))
			f.want(res, tc.status, append(tc.texts, "Вернуться в Telegram")...)
			if strings.Contains(res.text, "<script") {
				t.Error("html is not escaped")
			}
			f.wantFailures(tc.reason)
			if len(f.events.connected) != 0 {
				t.Error("connected after an error")
			}
			if tc.param == "error" {
				f.wantNoExchange()
			}
		})
	}
}

func TestResultNotSaved(t *testing.T) {
	for _, provider := range []domain.Provider{domain.ProviderTwitch, domain.ProviderDonatty} {
		f := newFixture(t)
		f.events.err = errors.New("disk is full")
		c := f.browser()
		state := f.press(c, f.link(provider, owner))
		res := f.do(c, "GET", callbackPath(provider, "code", secret, "state", state))
		f.want(res, http.StatusInternalServerError, "не завершён")
		if strings.Contains(res.text, "disk") {
			t.Error("the page shows internal details")
		}
	}
}

func TestLostOwnership(t *testing.T) {
	f := newFixture(t)
	invite := domain.NewCode()
	if err := f.store.CreateInvite(t.Context(), f.profile, domain.HashCode(invite), f.clock.now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.AcceptInvite(t.Context(), domain.HashCode(invite), admin); err != nil {
		t.Fatal(err)
	}
	for name, user := range map[string]int64{"admin": admin, "stranger": 1003} {
		code := f.link(domain.ProviderTwitch, user)
		f.want(f.do(f.browser(), "GET", "/connect/"+code), http.StatusForbidden, "Нет доступа")
		res := f.do(f.browser(), "POST", "/connect/"+code)
		f.want(res, http.StatusForbidden)
		if len(res.Cookies()) != 0 {
			t.Errorf("%s: got a cookie", name)
		}
	}
	// A transfer cancels the sign-in in the store, so imitate one that slipped through.
	for _, param := range []string{"code", "error"} {
		c, code := f.browser(), f.link(domain.ProviderTwitch, admin)
		state := domain.NewCode()
		cookie := domain.NewCode()
		if _, err := f.store.StartLogin(t.Context(), domain.HashCode(code), domain.LoginStart{StateHash: domain.HashCode(state), BrowserHash: domain.HashCode(cookie)}); err != nil {
			t.Fatal(err)
		}
		res := f.do(c, "GET", callbackPath(domain.ProviderTwitch, param, "access_denied", "state", state), "Cookie", cookieName(state)+"="+cookie)
		f.want(res, http.StatusForbidden, "Нет доступа")
	}
	f.wantNoExchange()
	f.wantFailures()
}

func TestProviderMismatch(t *testing.T) {
	f := newFixture(t)
	c := f.browser()
	state := f.press(c, f.link(domain.ProviderTwitch, owner))
	f.want(f.do(c, "GET", callbackPath(domain.ProviderDonatty, "code", secret, "state", state)), http.StatusBadRequest)
	f.wantNoExchange()
	f.wantFailures(domain.LoginInvalid)
}

func TestDonattyDisabled(t *testing.T) {
	f := newFixture(t)
	f.donatty.disabled = true
	code := f.link(domain.ProviderDonatty, owner)
	f.want(f.do(f.browser(), "GET", "/connect/"+code), http.StatusServiceUnavailable, "выключено")
	f.want(f.do(f.browser(), "POST", "/connect/"+code), http.StatusServiceUnavailable)
}

func TestCrossOriginPost(t *testing.T) {
	f := newFixture(t)
	path := "/connect/" + f.link(domain.ProviderTwitch, owner)
	for name, tc := range map[string]struct {
		header []string
		status int
	}{
		"cross-site":             {[]string{"Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example.com"}, http.StatusForbidden},
		"sibling host":           {[]string{"Sec-Fetch-Site", "same-site", "Origin", "https://evil.example.com"}, http.StatusForbidden},
		"old browser, foreign":   {[]string{"Origin", "https://evil.example.com"}, http.StatusForbidden},
		"old browser, null":      {[]string{"Origin", "null"}, http.StatusForbidden},
		"same origin":            {[]string{"Sec-Fetch-Site", "same-origin", "Origin", publicURL}, http.StatusSeeOther},
		"old browser, same":      {[]string{"Origin", f.https.URL}, http.StatusSeeOther},
		"old browser, new host":  {[]string{"Origin", publicURL}, http.StatusSeeOther},
		"opened by the user":     {[]string{"Sec-Fetch-Site", "none"}, http.StatusSeeOther},
		"no headers, not a site": {nil, http.StatusSeeOther},
	} {
		t.Run(name, func(t *testing.T) {
			res := f.do(f.browser(), "POST", path, tc.header...)
			f.want(res, tc.status)
			if tc.status == http.StatusForbidden && len(res.Cookies()) != 0 {
				t.Error("a rejected request got a cookie")
			}
		})
	}
}

func TestEscaping(t *testing.T) {
	const evil = `<script>alert("x")</script>`
	f := newFixture(t)
	f.donatty.account.DisplayName = evil
	if err := f.store.SetTwitch(t.Context(), f.profile, domain.TwitchUser{ID: "42", Login: evil}); err != nil {
		t.Fatal(err)
	}
	code, c := f.link(domain.ProviderDonatty, owner), f.browser()
	before := f.do(c, "GET", "/connect/"+code)
	state := f.press(c, code)
	after := f.do(c, "GET", callbackPath(domain.ProviderDonatty, "code", secret, "state", state))
	for i, res := range []response{before, after} {
		if strings.Contains(res.text, "<script") {
			t.Error("html is not escaped")
		}
		if got := strings.Count(res.text, "&lt;script&gt;"); got != i+1 {
			t.Errorf("%d escaped names, want %d", got, i+1)
		}
	}
}

func TestHeadersAndRoutes(t *testing.T) {
	f := newFixture(t)
	twitch, donatty := f.link(domain.ProviderTwitch, owner), f.link(domain.ProviderDonatty, owner)
	for _, tc := range []struct {
		method, path string
		status       int
		form         string
	}{
		{"GET", "/connect/" + twitch, 200, "'self' https://*.twitch.tv"},
		{"GET", "/connect/" + donatty, 200, "'self' https://*.donatty.com"},
		{"POST", "/connect/" + twitch, 303, "'none'"},
		{"GET", "/connect/unknown", 404, "'none'"},
		{"GET", "/oauth/twitch/callback", 400, "'none'"},
		{"GET", "/healthz", 200, "'none'"},
		{"HEAD", "/healthz", 200, "'none'"},
		{"GET", "/privacy", 200, "'none'"},
		{"POST", "/privacy", 405, "'none'"},
		{"GET", "/", 404, "'none'"},
		{"GET", "/connect/", 404, "'none'"},
		{"GET", "/connect/a/b", 404, "'none'"},
		{"GET", "/oauth/other/callback", 404, "'none'"},
		{"DELETE", "/connect/" + twitch, 405, "'none'"},
		{"POST", "/oauth/twitch/callback", 405, "'none'"},
		{"HEAD", "/oauth/donatty/callback", 405, "'none'"},
		{"POST", "/healthz", 405, "'none'"},
	} {
		t.Run(tc.method+" "+tc.path[:min(len(tc.path), 24)], func(t *testing.T) {
			res := f.do(f.browser(), tc.method, tc.path)
			f.want(res, tc.status)
			csp := res.Header.Get("Content-Security-Policy")
			for _, part := range []string{"default-src 'none'; ", "form-action " + tc.form + ";", "frame-ancestors 'none'", "base-uri 'none'"} {
				if !strings.Contains(csp, part) {
					t.Errorf("no %q in %q", part, csp)
				}
			}
			if strings.Contains(csp, "unsafe") {
				t.Error("unsafe policy")
			}
			for name, want := range map[string]string{
				"Cache-Control": "no-store", "Referrer-Policy": "same-origin",
				"X-Content-Type-Options": "nosniff", "X-Robots-Tag": "noindex, nofollow",
			} {
				if got := res.Header.Get(name); got != want {
					t.Errorf("%s: %q, want %q", name, got, want)
				}
			}
			if _, rest, ok := strings.Cut(res.text, "<style>"); ok {
				style, _, _ := strings.Cut(rest, "</style>")
				sum := sha256.Sum256([]byte(style))
				if !strings.Contains(csp, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
					t.Error("the policy blocks the style")
				}
			}
		})
	}
}

func TestLogsHaveNoSecrets(t *testing.T) {
	f := newFixture(t)
	c := f.browser()
	code := f.link(domain.ProviderTwitch, owner)
	f.do(c, "GET", "/connect/"+code)
	f.do(c, "GET", callbackPath(domain.ProviderTwitch, "code", secret, "state", f.press(c, code)))
	f.twitch.identify = func(context.Context, string) (domain.TwitchUser, error) {
		return domain.TwitchUser{}, &url.Error{Op: "Post", URL: "https://id.twitch.tv/?code=" + secret, Err: errors.New("refused")}
	}
	f.do(c, "GET", callbackPath(domain.ProviderTwitch, "code", secret, "state", f.press(c, f.link(domain.ProviderTwitch, owner))))
	f.do(f.browser(), "GET", callbackPath(domain.ProviderTwitch, "code", secret, "state", f.press(c, f.link(domain.ProviderTwitch, owner))))
	f.do(c, "GET", callbackPath(domain.ProviderDonatty, "code", secret, "state", f.press(c, f.link(domain.ProviderDonatty, owner))))
	f.do(c, "GET", "/"+secret+"?state="+secret)
	f.secrets = append(f.secrets, secret, "my_channel", "My Donatty", f.donatty.started)
	logs := f.logs.String()
	for _, s := range f.secrets {
		if s == "" || strings.Contains(logs, s) {
			t.Errorf("%q in the logs", s)
		}
	}
	for _, event := range []string{"login_started", "login_completed", "login_failed", "login_rejected", "web_request"} {
		if !strings.Contains(logs, `"component":"web","event":"`+event+`"`) {
			t.Errorf("no event %s", event)
		}
	}
	if !strings.Contains(logs, `"route":"GET /connect/{code}"`) {
		t.Error("no route pattern")
	}
}

func TestHealth(t *testing.T) {
	calls := 0
	var failure error
	f := newFixture(t, func(o *Options) {
		o.Health = func(context.Context) error { calls++; return failure }
	})
	c := f.browser()
	for range 5 {
		if res := f.do(c, "GET", "/healthz"); res.StatusCode != http.StatusOK || res.text != "ok" {
			t.Errorf("healthy: %d %q", res.StatusCode, res.text)
		}
	}
	if calls != 1 {
		t.Errorf("%d checks within a second", calls)
	}
	failure = errors.New("database is locked")
	f.clock.advance(healthTTL)
	if res := f.do(c, "GET", "/healthz"); res.StatusCode != http.StatusServiceUnavailable || res.text != "unavailable" {
		t.Errorf("unhealthy: %d %q", res.StatusCode, res.text)
	}
}

func TestPrivacy(t *testing.T) {
	f := newFixture(t)
	f.want(f.do(f.browser(), "GET", "/privacy"), http.StatusOK, "Политика конфиденциальности", "<h2>Что хранит бот</h2>",
		"Донаты, имена донатеров и их сообщения бот не запрашивает", `href="https://t.me/example_bot"`)
}

func TestBotUsername(t *testing.T) {
	calls, name := 0, `"><script>`
	f := newFixture(t, func(o *Options) {
		o.BotUsername = func(context.Context) (string, error) { calls++; return name, nil }
	})
	c := f.browser()
	for range 3 {
		res := f.do(c, "GET", "/connect/unknown")
		f.want(res, http.StatusNotFound, "Вернитесь в Telegram")
		if strings.Contains(res.text, "t.me") {
			t.Error("a wrong name was used")
		}
	}
	if calls != 1 {
		t.Errorf("%d calls, a failure must not be repeated at once", calls)
	}
	name = "@example_bot"
	f.clock.advance(usernameRetry)
	for range 3 {
		f.want(f.do(c, "GET", "/connect/unknown"), http.StatusNotFound, `href="https://t.me/example_bot"`)
	}
	if calls != 2 {
		t.Errorf("%d calls, a name must be remembered", calls)
	}
}

type failingMembers struct{ err error }

func (m failingMembers) Role(context.Context, int64, int64) (domain.Role, error) { return "", m.err }

func TestStoreFailure(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.Members = failingMembers{errors.New("disk failure")} })
	res := f.do(f.browser(), "GET", "/connect/"+f.link(domain.ProviderTwitch, owner))
	f.want(res, http.StatusServiceUnavailable, "сломалось")
	if strings.Contains(res.text, "disk") || !strings.Contains(f.logs.String(), "login_store_failed") {
		t.Error("the error must be in the log only")
	}
}

func TestPanic(t *testing.T) {
	f := newFixture(t)
	f.twitch.identify = func(context.Context, string) (domain.TwitchUser, error) { panic("leaked " + secret) }
	c := f.browser()
	for range maxConcurrent + 1 { // a panic must free the slot
		state := f.press(c, f.link(domain.ProviderTwitch, owner))
		res := f.do(c, "GET", callbackPath(domain.ProviderTwitch, "code", "x", "state", state))
		f.want(res, http.StatusInternalServerError, "сломалось")
		if strings.Contains(res.text, secret) {
			t.Fatal("the page shows the panic")
		}
	}
	if logs := f.logs.String(); strings.Contains(logs, secret) || !strings.Contains(logs, "web_panic") {
		t.Error("wrong log of the panic")
	}
}

func TestOverload(t *testing.T) {
	f := newFixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	slots := make(chan struct{}, 1)
	h := f.srv.wrap(f.srv.limit(slots, func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	first, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(first, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))
	}()
	<-started
	for range 3 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
			t.Errorf("overload: %d", rec.Code)
		}
	}
	close(release)
	<-done
	if first.Code != http.StatusNoContent || len(slots) != 0 {
		t.Error("the first request was not served")
	}
	if n := strings.Count(f.logs.String(), "web_overloaded"); n != 1 {
		t.Errorf("%d records about overload", n)
	}
}

func TestBrowserLeavesDuringExchange(t *testing.T) {
	f := newFixture(t)
	c := f.browser()
	state := f.press(c, f.link(domain.ProviderTwitch, owner))
	cookies := c.Jar.Cookies(mustParse(t, f.https.URL+"/oauth/"))

	ctx, leave := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(ctx, "GET", callbackPath(domain.ProviderTwitch, "code", secret, "state", state), nil)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	f.twitch.identify = func(ctx context.Context, _ string) (domain.TwitchUser, error) {
		leave()
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the exchange has no deadline")
		}
		return domain.TwitchUser{ID: "42", Login: "my_channel"}, ctx.Err()
	}
	f.srv.Handler().ServeHTTP(httptest.NewRecorder(), req)
	if req.Context().Err() == nil || len(f.events.connected) != 1 || f.events.ctxErr != nil {
		t.Error("the sign-in was interrupted")
	}
}

func mustParse(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestGracefulShutdown(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	f := newFixture(t, func(o *Options) {
		o.Health = func(context.Context) error { close(started); <-release; return nil }
	})
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	ctx, stop := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- f.srv.serve(ctx, &closeListener{Listener: ln, closed: closed}) }()

	type result struct {
		body string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/healthz", nil)
		if err != nil {
			got <- result{"", err}
			return
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			got <- result{"", err}
			return
		}
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		got <- result{string(body), err}
	}()
	<-started
	stop()
	<-closed // no new connections, the old request is still served
	select {
	case err := <-stopped:
		t.Fatalf("stopped before the request was finished: %v", err)
	default:
	}
	close(release)
	if r := <-got; r.err != nil || r.body != "ok" {
		t.Errorf("the request was interrupted: %+v", r)
	}
	if err := <-stopped; err != nil {
		t.Errorf("stop: %v", err)
	}
}

type closeListener struct {
	net.Listener
	once   sync.Once
	closed chan struct{}
}

func (l *closeListener) Close() error {
	defer l.once.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

func TestRunReportsBusyAddress(t *testing.T) {
	f := newFixture(t)
	f.srv.opts.Listen = f.https.Listener.Addr().String()
	if err := f.srv.Run(t.Context()); err == nil {
		t.Error("no error for a busy address")
	}
}

func TestServerErrorLog(t *testing.T) {
	f := newFixture(t)
	_, _ = errorWriter{f.srv.log}.Write([]byte("http: error in https://example.com/?code=" + secret + "\nsecond line " + secret))
	if logs := f.logs.String(); strings.Contains(logs, secret) || !strings.Contains(logs, "web_server_error") {
		t.Errorf("wrong log: %s", logs)
	}
}

func TestTimeoutsFit(t *testing.T) {
	if storeTimeout+exchangeTimeout+eventsTimeout+usernameTimeout >= writeTimeout {
		t.Error("the page cannot be sent after a slow exchange")
	}
}
