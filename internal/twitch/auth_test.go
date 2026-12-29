package twitch

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

func TestAuthorizeURL(t *testing.T) {
	f := newFake(t)
	u, err := url.Parse(f.client.AuthorizeURL("a&b=c"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme+"://"+u.Host+u.Path != authorizeEndpoint || !q.Has("scope") || q.Get("scope") != loginScope || strings.Contains(u.String(), testSecret) {
		t.Errorf("wrong address %s", u)
	}
	for name, want := range map[string]string{
		"client_id": "client-id", "redirect_uri": "https://bot.example.com/oauth/twitch/callback",
		"response_type": "code", "state": "a&b=c", "force_verify": "true",
	} {
		if q.Get(name) != want {
			t.Errorf("%s = %q", name, q.Get(name))
		}
	}
}

func TestIdentify(t *testing.T) {
	f := newFake(t)
	user, err := f.client.Identify(t.Context(), testCode)
	if err != nil {
		t.Fatal(err)
	}
	if user != (domain.TwitchUser{ID: "1001", Login: "my_channel"}) {
		t.Errorf("got %+v", user)
	}
	form := f.last(pathToken).form
	if form.Get("code") != testCode || form.Get("redirect_uri") != "https://bot.example.com/oauth/twitch/callback" || form.Get("client_secret") != testSecret {
		t.Error("wrong exchange request")
	}
	users := f.last(pathUsers)
	if len(users.query) != 0 || users.header.Get("Authorization") != "Bearer "+testUserToken || users.header.Get("Client-Id") != "client-id" {
		t.Error("wrong user request")
	}
	checkRevoked(f)
	f.checkHealth(true, true, true)
}

func checkRevoked(f *fake) {
	f.t.Helper()
	c := f.last(pathRevoke)
	if c.method != http.MethodPost || c.form.Get("token") != testUserToken || c.form.Get("client_id") != "client-id" || len(c.query) != 0 {
		f.t.Error("wrong revoke request")
	}
}

func TestIdentifyExchangeFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		handler   http.HandlerFunc
		temporary bool
	}{
		"denied":        {reply(400, `{"message":"`+remoteText+`"}`), false},
		"unavailable":   {reply(503, remoteText), true},
		"response lost": {dropConnection, true},
		"rate limited":  {rateLimited(testNow), true},
		"malformed":     {reply(200, remoteText), true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.handlers[pathToken] = tc.handler
			user, err := f.client.Identify(t.Context(), testCode)
			f.checkError(err)
			if errors.Is(err, domain.ErrTemporary) != tc.temporary || user != (domain.TwitchUser{}) {
				t.Errorf("got %+v, %v", user, err)
			}
			if len(f.calls) != 1 {
				t.Errorf("%d requests, the exchange must not be repeated", len(f.calls))
			}
		})
	}
	t.Run("response lost on a reused connection", func(t *testing.T) {
		f := newFake(t)
		if _, err := f.client.Streams(t.Context(), []string{"1"}); err != nil {
			t.Fatal(err)
		}
		f.handlers[pathToken] = dropConnection
		before := f.count(pathToken)
		_, err := f.client.Identify(t.Context(), testCode)
		f.checkError(err)
		if n := f.count(pathToken) - before; n != 1 {
			t.Errorf("%d exchanges", n)
		}
	})
	t.Run("nothing to exchange", func(t *testing.T) {
		f := newFake(t)
		_, err := f.client.Identify(t.Context(), "")
		f.checkError(err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err = f.client.Identify(ctx, testCode); !errors.Is(err, context.Canceled) || len(f.calls) != 0 {
			t.Errorf("%d requests, %v", len(f.calls), err)
		}
	})
}

func TestIdentifyRevokesAfterUserFailure(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"unauthorized": reply(401, remoteText),
		"unavailable":  reply(500, remoteText),
		"malformed":    reply(200, remoteText),
		"no user":      reply(200, `{"data":[]}`),
		"bad ID":       reply(200, `{"data":[{"id":"","login":"my_channel"}]}`),
		"bad login":    reply(200, `{"data":[{"id":"1","login":"../`+remoteText+`"}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.handlers[pathUsers] = handler
			_, err := f.client.Identify(t.Context(), testCode)
			f.checkError(err)
			checkRevoked(f)
		})
	}
}

func TestIdentifyRevokesAfterCancellation(t *testing.T) {
	for _, path := range []string{pathToken, pathUsers} {
		t.Run(path, func(t *testing.T) {
			f := newFake(t)
			ctx, cancel := context.WithCancel(t.Context())
			next := f.handlers[path]
			f.handlers[path] = func(w http.ResponseWriter, r *http.Request) {
				cancel()
				next(w, r)
			}
			_, err := f.client.Identify(ctx, testCode)
			if path == pathToken && !errors.Is(err, context.Canceled) {
				t.Errorf("got %v", err)
			}
			checkRevoked(f)
		})
	}
}

func TestIdentifyRevokeFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		handler  http.HandlerFunc
		requests int
	}{
		"invalid token": {reply(400, remoteText), 1},
		"unavailable":   {reply(500, remoteText), 3},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.handlers[pathRevoke] = tc.handler
			user, err := f.client.Identify(t.Context(), testCode)
			if err != nil || user.ID != "1001" {
				t.Errorf("got %+v, %v", user, err)
			}
			if n := f.count(pathRevoke); n != tc.requests {
				t.Errorf("%d revoke requests", n)
			}
			logs := f.logs.String()
			if !strings.Contains(logs, `"event":"`+eventRevokeFailed+`"`) || !strings.Contains(logs, `"component":"twitch"`) {
				t.Errorf("no log record: %s", logs)
			}
		})
	}
}
