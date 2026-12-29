package twitch

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

func TestStreamsBatches(t *testing.T) {
	f := newFake(t)
	var ids []string
	for i := range 250 {
		ids = append(ids, strconv.Itoa(1000+i), strconv.Itoa(1000+i))
	}
	input := slices.Clone(ids)
	got, err := f.client.Streams(t.Context(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, input) {
		t.Error("the argument was changed")
	}
	if len(got) != 250 {
		t.Errorf("got %d streams", len(got))
	}
	want := domain.Stream{
		ID: "91000", UserID: "1000", UserLogin: "my_channel", UserName: "My Channel", Title: "Hello", Game: "Chess",
		ThumbnailURL: "https://static-cdn.jtvnw.net/x-{width}x{height}.jpg", StartedAt: time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC),
	}
	if got["1000"] != want {
		t.Errorf("got %+v", got["1000"])
	}
	seen := map[string]int{}
	var sizes []int
	for _, c := range f.calls {
		if c.path != pathStreams {
			continue
		}
		sizes = append(sizes, len(c.query["user_id"]))
		for _, id := range c.query["user_id"] {
			seen[id]++
		}
		if c.query.Get("first") != "100" || c.header.Get("Client-Id") != "client-id" || c.header.Get("Authorization") != "Bearer app-token-1" {
			t.Errorf("wrong request: %v %v", c.query, c.header)
		}
	}
	if !slices.Equal(sizes, []int{100, 100, 50}) || len(seen) != 250 {
		t.Errorf("batches %v, %d IDs", sizes, len(seen))
	}
	if n := f.count(pathToken); n != 1 {
		t.Errorf("%d token requests", n)
	}
	f.checkHealth(true, true, true, true)
}

func TestStreamsInput(t *testing.T) {
	f := newFake(t)
	got, err := f.client.Streams(t.Context(), nil)
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("empty input: %v, %v", got, err)
	}
	_, err = f.client.Streams(t.Context(), []string{"1", ""})
	f.checkError(err)
	if len(f.calls) != 0 {
		t.Errorf("unexpected requests: %v", f.calls)
	}
}

func TestStreamsTypes(t *testing.T) {
	f := newFake(t)
	f.handlers[pathStreams] = reply(200, `{"data":[`+streamJSON("1", "live")+`,`+streamJSON("2", "")+`,`+streamJSON("3", "rerun")+`]}`)
	got, err := f.client.Streams(t.Context(), []string{"1", "2", "3", "4"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["2"]; len(got) != 2 || !ok {
		t.Errorf("got %v", got)
	}
}

func TestStreamsMalformed(t *testing.T) {
	for name, body := range map[string]string{
		"empty":            ``,
		"html":             `<html>` + remoteText,
		"truncated":        `{"data":[` + streamJSON("1", "live"),
		"no data":          `{"message":"` + remoteText + `"}`,
		"null data":        `{"data":null}`,
		"wrong type":       `{"data":[{"id":123}]}`,
		"no user":          `{"data":[{"id":"1","user_login":"my_channel"}]}`,
		"foreign user":     `{"data":[` + streamJSON("2", "live") + `]}`,
		"no stream ID":     `{"data":[{"user_id":"1","user_login":"my_channel","type":"live"}]}`,
		"bad login":        `{"data":[{"id":"1","user_id":"1","user_login":"a/b","type":"live"}]}`,
		"wrong start time": `{"data":[{"id":"1","user_id":"1","user_login":"my_channel","started_at":"` + remoteText + `"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.handlers[pathStreams] = reply(200, body)
			got, err := f.client.Streams(t.Context(), []string{"1"})
			f.checkError(err)
			if got != nil || !errors.Is(err, domain.ErrTemporary) {
				t.Errorf("got %v, %v", got, err)
			}
			f.checkHealth(true, false)
		})
	}
}

func TestStreamsPartialFailure(t *testing.T) {
	f := newFake(t)
	f.handlers[pathStreams] = sequence(f.allLive, reply(503, remoteText))
	var ids []string
	for i := range 150 {
		ids = append(ids, strconv.Itoa(i+1))
	}
	got, err := f.client.Streams(t.Context(), ids)
	f.checkError(err)
	if got != nil || !errors.Is(err, domain.ErrTemporary) {
		t.Errorf("got %d streams, %v", len(got), err)
	}
	f.checkHealth(true, true, false)
}

func TestTokenRenewedAfter401(t *testing.T) {
	f := newFake(t)
	f.handlers[pathStreams] = sequence(reply(401, remoteText), f.allLive)
	got, err := f.client.Streams(t.Context(), []string{"1"})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, %v", got, err)
	}
	if auth := f.last(pathStreams).header.Get("Authorization"); auth != "Bearer app-token-2" {
		t.Errorf("old token was used: %s", auth)
	}

	f.handlers[pathStreams] = reply(401, remoteText)
	before := f.count(pathStreams)
	_, err = f.client.Streams(t.Context(), []string{"1"})
	f.checkError(err)
	if errors.Is(err, domain.ErrTemporary) || f.count(pathStreams)-before != 2 || f.count(pathToken) != 3 {
		t.Errorf("wrong handling of a repeated 401: %v", err)
	}
}

func TestTokenRenewedBeforeExpiry(t *testing.T) {
	f := newFake(t)
	for _, step := range []struct {
		advance time.Duration
		tokens  int
	}{{0, 1}, {49 * time.Minute, 1}, {2 * time.Minute, 2}, {time.Minute, 2}} {
		f.advance(step.advance)
		if _, err := f.client.Streams(t.Context(), []string{"1"}); err != nil {
			t.Fatal(err)
		}
		if n := f.count(pathToken); n != step.tokens {
			t.Errorf("after %s: %d token requests, want %d", step.advance, n, step.tokens)
		}
	}
	if form := f.last(pathToken).form; form.Get("grant_type") != "client_credentials" || form.Get("client_secret") != testSecret {
		t.Errorf("wrong token request")
	}
}

func TestTokenSingleFlight(t *testing.T) {
	f := newFake(t)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if _, err := f.client.Streams(t.Context(), []string{"1"}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := f.count(pathToken); n != 1 {
		t.Errorf("%d token requests", n)
	}
}

func TestTokenWaitRespectsContext(t *testing.T) {
	f := newFake(t)
	f.client.token.lock <- struct{}{} // another goroutine renews the token
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.client.Streams(ctx, []string{"1"}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func TestTokenFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		handler   http.HandlerFunc
		temporary bool
		requests  int
	}{
		"wrong secret": {reply(403, `{"message":"`+remoteText+`"}`), false, 1},
		"unavailable":  {reply(500, remoteText), true, 3},
		"no token":     {reply(200, `{"expires_in":100}`), true, 3},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.handlers[pathToken] = tc.handler
			_, err := f.client.Streams(t.Context(), []string{"1"})
			f.checkError(err)
			if errors.Is(err, domain.ErrTemporary) != tc.temporary || f.count(pathToken) != tc.requests || f.count(pathStreams) != 0 {
				t.Errorf("%d requests, %v", f.count(pathToken), err)
			}
		})
	}
}

func rateLimited(reset time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if !reset.IsZero() {
			w.Header().Set("Ratelimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}
}

func TestRateLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		reset time.Time
		wait  time.Duration
	}{
		"short":     {testNow.Add(3 * time.Second), 3 * time.Second},
		"past":      {testNow.Add(-time.Minute), time.Second},
		"no header": {time.Time{}, time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.handlers[pathStreams] = sequence(rateLimited(tc.reset), f.allLive)
			if _, err := f.client.Streams(t.Context(), []string{"1"}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.slept, []time.Duration{tc.wait}) {
				t.Errorf("slept %v", f.slept)
			}
			f.checkHealth(true, true)
		})
	}
	t.Run("long", func(t *testing.T) {
		f := newFake(t)
		f.handlers[pathStreams] = rateLimited(testNow.Add(40 * time.Second))
		_, err := f.client.Streams(t.Context(), []string{"1"})
		f.checkError(err)
		var limited *domain.RetryAfterError
		if !errors.As(err, &limited) || limited.After != 40*time.Second || len(f.slept) != 0 || f.count(pathStreams) != 1 {
			t.Errorf("slept %v, %v", f.slept, err)
		}
		f.checkHealth(true)
	})
}

func TestRetries(t *testing.T) {
	for name, failure := range map[string]http.HandlerFunc{"5xx": reply(502, remoteText), "network": dropConnection} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			// net/http itself repeats a GET lost on a reused connection.
			f.network.DisableKeepAlives = true
			f.handlers[pathStreams] = sequence(failure, failure, f.allLive)
			if _, err := f.client.Streams(t.Context(), []string{"1"}); err != nil {
				t.Fatal(err)
			}
			if len(f.slept) != 2 || f.slept[0] < firstRetryDelay || f.slept[1] <= f.slept[0] {
				t.Errorf("slept %v", f.slept)
			}
			f.checkHealth(true, true)

			f.handlers[pathStreams] = failure
			_, err := f.client.Streams(t.Context(), []string{"1"})
			f.checkError(err)
			if !errors.Is(err, domain.ErrTemporary) || f.count(pathStreams) != 6 {
				t.Errorf("%d requests, %v", f.count(pathStreams), err)
			}
			f.checkHealth(true, true, false)
		})
	}
	t.Run("4xx is final", func(t *testing.T) {
		f := newFake(t)
		f.handlers[pathStreams] = reply(400, remoteText)
		_, err := f.client.Streams(t.Context(), []string{"1"})
		f.checkError(err)
		if errors.Is(err, domain.ErrTemporary) || f.count(pathStreams) != 1 {
			t.Errorf("%d requests, %v", f.count(pathStreams), err)
		}
		f.checkHealth(true)
	})
	t.Run("no wait beyond the deadline", func(t *testing.T) {
		f := newFake(t)
		f.handlers[pathStreams] = rateLimited(testNow.Add(5 * time.Second))
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		_, err := f.client.Streams(ctx, []string{"1"})
		if !errors.Is(err, domain.ErrTemporary) || len(f.slept) != 0 {
			t.Errorf("slept %v, %v", f.slept, err)
		}
	})
}

func TestRemoteTextInNetworkErrors(t *testing.T) {
	f := newFake(t)
	f.handlers[pathStreams] = func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = conn.Write([]byte(remoteText + "\r\n\r\n"))
		_ = conn.Close()
	}
	_, err := f.client.Streams(t.Context(), []string{"1"})
	f.checkError(err)
	if !errors.Is(err, domain.ErrTemporary) {
		t.Errorf("got %v", err)
	}
}

func TestTimeoutAndCancellation(t *testing.T) {
	hang := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	t.Run("timeout", func(t *testing.T) {
		f := newFake(t)
		if _, err := f.client.Streams(t.Context(), []string{"1"}); err != nil {
			t.Fatal(err)
		}
		f.handlers[pathStreams] = hang
		f.client.timeout = 20 * time.Millisecond
		_, err := f.client.Streams(t.Context(), []string{"1"})
		f.checkError(err)
		if !errors.Is(err, domain.ErrTemporary) || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("got %v", err)
		}
		f.checkHealth(true, true, false)
	})
	t.Run("cancellation", func(t *testing.T) {
		f := newFake(t)
		ctx, cancel := context.WithCancel(t.Context())
		f.handlers[pathStreams] = func(w http.ResponseWriter, r *http.Request) {
			cancel()
			hang(w, r)
		}
		_, err := f.client.Streams(ctx, []string{"1"})
		f.checkError(err)
		if !errors.Is(err, context.Canceled) || errors.Is(err, domain.ErrTemporary) || f.count(pathStreams) != 1 {
			t.Errorf("got %v", err)
		}
		f.checkHealth(true)
	})
}

func TestSleep(t *testing.T) {
	if err := sleep(t.Context(), time.Nanosecond); err != nil {
		t.Error(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func TestDefaults(t *testing.T) {
	c := New(Options{})
	if c.now == nil || c.log == nil || c.timeout != requestTimeout {
		t.Error("defaults are not set")
	}
	c.report(request{}, nil) // Health is nil
}
