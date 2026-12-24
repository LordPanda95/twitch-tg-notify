package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const testToken = "1:test"

// buffer is a log read while the bot writes it.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) { b.mu.Lock(); defer b.mu.Unlock(); return b.b.Write(p) }
func (b *buffer) String() string              { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

// telegram is a fake Bot API: updates go in, sent messages come out.
type telegram struct {
	*httptest.Server
	updates  chan string
	messages chan string
}

func newTelegram(t *testing.T) *telegram {
	t.Helper()
	tg := &telegram{updates: make(chan string, 10), messages: make(chan string, 10)}
	tg.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, method, _ := strings.Cut(r.URL.Path, "/bot"+testToken+"/")
		text := r.FormValue("text")
		w.Header().Set("Content-Type", "application/json")
		switch method {
		case "getUpdates":
			select {
			case u := <-tg.updates:
				_, _ = fmt.Fprintf(w, `{"ok":true,"result":[%s]}`, u)
			case <-time.After(20 * time.Millisecond):
				_, _ = io.WriteString(w, `{"ok":true,"result":[]}`)
			case <-r.Context().Done():
			}
		case "sendMessage":
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":5,"date":1,"chat":{"id":101,"type":"private"}}}`)
			tg.messages <- text
		case "getMe":
			_, _ = io.WriteString(w, `{"ok":true,"result":{"id":1,"is_bot":true,"first_name":"b","username":"example_bot"}}`)
		default:
			_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
		}
	}))
	t.Cleanup(tg.Close)
	return tg
}

type noNetwork struct{}

func (noNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("requests are forbidden in tests")
}

func freeAddress(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

func environment(t *testing.T, listen string) func(string) string {
	t.Helper()
	dir := t.TempDir()
	env := map[string]string{
		"TELEGRAM_BOT_TOKEN": testToken, "TWITCH_CLIENT_ID": "id", "TWITCH_CLIENT_SECRET": "twitch-secret",
		"PUBLIC_URL": "https://bot.example.com", "ENCRYPTION_KEY": strings.Repeat("ab", 32), "HTTP_LISTEN": listen,
		"DATABASE_PATH": filepath.Join(dir, "bot.db"), "BACKUP_DIR": filepath.Join(dir, "backups"), "OPERATOR_TELEGRAM_ID": "900",
	}
	return func(k string) string { return env[k] }
}

func receive[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("timeout: %s", what)
		panic("unreachable")
	}
}

// The whole bot: /start is answered, the health check passes, the stop is clean,
// and the second start uses the same database.
func TestBotStartsAnswersAndStops(t *testing.T) {
	tg := newTelegram(t)
	listen := freeAddress(t)
	env := environment(t, listen)
	for i := range 2 {
		var logs buffer
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- run(ctx, env, &logs, network{telegramURL: tg.URL, twitch: noNetwork{}}) }()
		tg.updates <- `{"update_id":"broken"}`
		tg.updates <- fmt.Sprintf(`{"update_id":%d,"message":{"message_id":1,"date":1,"text":"/start","from":{"id":101,"first_name":"Name"},"chat":{"id":101,"type":"private"}}}`, i+1)
		if text := receive(t, "the answer to /start", tg.messages); !strings.Contains(text, "Привет") {
			t.Errorf("answer %q", text)
		}
		if err := healthcheck(t.Context(), listen); err != nil {
			t.Error(err)
		}
		cancel()
		if err := receive(t, "the stop", done); err != nil {
			t.Error(err)
		}
		if err := healthcheck(t.Context(), listen); err == nil {
			t.Error("a stopped bot is healthy")
		}
		out := logs.String()
		for _, event := range []string{"bot_starting", "storage_ready", "telegram_polling_started", "telegram_decode_failed", "web_started", "bot_stopping", "bot_stopped"} {
			if !strings.Contains(out, `"event":"`+event+`"`) {
				t.Errorf("no event %s", event)
			}
		}
		for _, secret := range []string{testToken, "twitch-secret", tg.URL, "Name"} {
			if strings.Contains(out, secret) {
				t.Errorf("%q is in the logs", secret)
			}
		}
		for line := range strings.Lines(out) {
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil || rec["component"] == nil || rec["event"] == nil {
				t.Errorf("wrong log line %s", line)
			}
		}
	}
}

func TestBusyAddressStopsTheBot(t *testing.T) {
	tg := newTelegram(t)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	err = run(t.Context(), environment(t, ln.Addr().String()), io.Discard, network{telegramURL: tg.URL, twitch: noNetwork{}})
	if err == nil || !strings.Contains(err.Error(), "web: listen") {
		t.Errorf("got %v", err)
	}
}

func TestMissingSettings(t *testing.T) {
	err := run(t.Context(), func(string) string { return "" }, io.Discard, network{})
	if err == nil || !strings.Contains(err.Error(), "TELEGRAM_BOT_TOKEN is required") {
		t.Errorf("got %v", err)
	}
}

func TestSupervise(t *testing.T) {
	works := component{"works", func(ctx context.Context) error { <-ctx.Done(); return nil }}
	t.Run("a failure stops the rest", func(t *testing.T) {
		broken := component{"broken", func(context.Context) error { return errors.New("oops") }}
		if err := supervise(t.Context(), []component{works, broken}, func() {}); err == nil || err.Error() != "broken: oops" {
			t.Errorf("got %v", err)
		}
	})
	t.Run("an early return is a failure", func(t *testing.T) {
		early := component{"early", func(context.Context) error { return nil }}
		if err := supervise(t.Context(), []component{works, early}, func() {}); err == nil {
			t.Error("no error")
		}
	})
	t.Run("the stop is limited in time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			stuck := component{"stuck", func(context.Context) error { <-release; return nil }}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			start := time.Now()
			if err := supervise(ctx, []component{works, stuck}, func() {}); !errors.Is(err, errShutdownTimeout) || time.Since(start) != shutdownTimeout {
				t.Errorf("got %v after %v", err, time.Since(start))
			}
			close(release)
		})
	})
}

func TestHealthcheckAddress(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	for _, listen := range []string{":" + port, "0.0.0.0:" + port, "[::]:" + port, "127.0.0.1:" + port} {
		if err := healthcheck(t.Context(), listen); err != nil {
			t.Errorf("%s: %v", listen, err)
		}
	}
	status = http.StatusServiceUnavailable
	if healthcheck(t.Context(), ":"+port) == nil || healthcheck(t.Context(), "nonsense") == nil {
		t.Error("a failure is not reported")
	}
}
