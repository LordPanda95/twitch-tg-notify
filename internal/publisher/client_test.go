package publisher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const (
	testToken   = "42:test"
	testChannel = int64(-1000000000000)
	testUser    = int64(1000)
	okMessage   = `{"ok":true,"result":{"message_id":7,"date":1,"chat":{"id":1,"type":"channel"}}}`
	okTrue      = `{"ok":true,"result":true}`
	okMe        = `{"ok":true,"result":{"id":42,"is_bot":true,"first_name":"Bot","username":"example_bot"}}`
)

var testRef = domain.PostRef{ChannelID: testChannel, MessageID: 7}

type received struct {
	method string
	form   map[string]string
	files  map[string][]byte
	at     time.Time
}

// reply answers a request. Zero status drops the connection without an answer.
type reply struct {
	status int
	body   string
	delay  time.Duration
}

func refusal(status int, description string) reply {
	body, _ := json.Marshal(map[string]any{"ok": false, "error_code": status, "description": description})
	return reply{status: status, body: string(body)}
}

func tooMany(seconds string) reply {
	return reply{status: 429, body: `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":` + seconds + `}}`}
}

// fakeAPI answers with the queued replies of a method and then with success.
type fakeAPI struct {
	t       *testing.T
	mu      sync.Mutex
	replies map[string][]reply
	got     []received
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := received{method: path.Base(r.URL.Path), form: map[string]string{}, files: map[string][]byte{}, at: time.Now()}
	if r.ContentLength != 0 {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if err := r.ParseMultipartForm(1 << 20); err != nil { //nolint:gosec // the body is limited above
			f.t.Errorf("bad form: %v", err)
		} else {
			for k, v := range r.MultipartForm.Value {
				rec.form[k] = v[0]
			}
			for k, v := range r.MultipartForm.File {
				file, _ := v[0].Open()
				rec.files[k], _ = io.ReadAll(file)
				_ = file.Close()
			}
		}
	}
	f.mu.Lock()
	f.got = append(f.got, rec)
	answer := reply{status: 200, body: okTrue}
	switch {
	case len(f.replies[rec.method]) > 0:
		answer = f.replies[rec.method][0]
		f.replies[rec.method] = f.replies[rec.method][1:]
	case rec.method == "getMe":
		answer.body = okMe
	case strings.HasPrefix(rec.method, "send"), strings.HasPrefix(rec.method, "edit"):
		answer.body = okMessage
	}
	f.mu.Unlock()
	if answer.delay > 0 {
		select {
		case <-time.After(answer.delay):
		case <-r.Context().Done():
		}
	}
	if answer.status == 0 {
		panic(http.ErrAbortHandler)
	}
	if answer.status == http.StatusTemporaryRedirect {
		w.Header().Set("Location", "/elsewhere")
	}
	w.WriteHeader(answer.status)
	_, _ = io.WriteString(w, answer.body)
}

func (f *fakeAPI) requests(method string) []received {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []received
	for _, r := range f.got {
		if method == "" || r.method == method {
			out = append(out, r)
		}
	}
	return out
}

type health struct {
	mu   sync.Mutex
	errs []error
}

func (h *health) Report(service domain.Service, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if service != domain.ServiceTelegram {
		err = errors.New("wrong service")
	}
	h.errs = append(h.errs, err)
}

type fixture struct {
	*Client
	posts  *Posts
	api    *fakeAPI
	health *health
	logs   *bytes.Buffer
	server *httptest.Server
}

func newFixture(t *testing.T, replies map[string][]reply) *fixture {
	t.Helper()
	f := &fixture{api: &fakeAPI{t: t, replies: replies}, health: &health{}, logs: &bytes.Buffer{}}
	if replies == nil {
		f.api.replies = map[string][]reply{}
	}
	f.server = httptest.NewTestServer(t, f.api)
	f.connect(t, f.server.Client().Transport, "http://example.com")
	return f
}

func (f *fixture) connect(t *testing.T, rt http.RoundTripper, address string) {
	t.Helper()
	b, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithServerURL(address), bot.WithHTTPClient(time.Minute, newHTTPClient(rt)))
	if err != nil {
		t.Fatal(err)
	}
	// A plain handler: the logs are checked for secrets without the cleaning of the logging package.
	f.Client = New(Options{Bot: b, Health: f.health, Logger: slog.New(slog.NewJSONHandler(f.logs, nil))})
	f.posts = f.Posts()
}

// bubble runs a test with virtual time and checks that nothing secret leaks.
func bubble(t *testing.T, replies map[string][]reply, test func(t *testing.T, f *fixture)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, replies)
		test(t, f)
		checkClean(t, f.logs.String())
	})
}

func checkClean(t *testing.T, s string) {
	t.Helper()
	for _, secret := range []string{testToken, "example.com", "/bot", "secret text"} {
		if strings.Contains(s, secret) {
			t.Errorf("%q leaked: %s", secret, s)
		}
	}
}

// advance moves the virtual clock of a bubble.
func advance(d time.Duration) { <-time.After(d) }

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("got error %v, want %v", err, want)
	}
	if err != nil {
		checkClean(t, err.Error())
	}
}

func TestSendPost(t *testing.T) {
	post := domain.Post{CaptionHTML: "<b>x</b>", Keyboard: domain.Keyboard{{{Text: "Watch", URL: "https://example.com/"}}}}
	bubble(t, nil, func(t *testing.T, f *fixture) {
		for _, image := range []domain.Image{{FileID: "file"}, {JPEG: []byte("jpeg")}, {}} {
			ref, err := f.posts.Send(t.Context(), testChannel, post, image)
			if err != nil || ref != testRef {
				t.Fatalf("got %v, %v", ref, err)
			}
		}
		got := f.api.requests("sendPhoto")
		if got[0].form["photo"] != "file" || string(got[1].files["photo"]) != "jpeg" || !bytes.Equal(got[2].files["photo"], placeholder) {
			t.Error("wrong pictures")
		}
		form := got[0].form
		if form["chat_id"] != "-1000000000000" || form["caption"] != post.CaptionHTML || form["parse_mode"] != "HTML" ||
			form["reply_markup"] != `{"inline_keyboard":[[{"text":"Watch","url":"https://example.com/"}]]}` {
			t.Errorf("wrong form: %v", form)
		}
		if len(f.health.errs) != 3 || f.health.errs[0] != nil {
			t.Errorf("wrong health: %v", f.health.errs)
		}
	})
}

func TestEditPost(t *testing.T) {
	bubble(t, nil, func(t *testing.T, f *fixture) {
		post := domain.Post{CaptionHTML: "text"}
		for _, image := range []domain.Image{{FileID: "file"}, {JPEG: []byte("jpeg")}} {
			wantErr(t, f.posts.EditMedia(t.Context(), testRef, post, image), nil)
		}
		wantErr(t, f.posts.EditCaption(t.Context(), testRef, post), nil)
		media := f.api.requests("editMessageMedia")
		if !strings.Contains(media[0].form["media"], `"media":"file"`) || !strings.Contains(media[0].form["media"], `"caption":"text"`) {
			t.Errorf("wrong media: %v", media[0].form)
		}
		if string(media[1].files["stream.jpg"]) != "jpeg" || !strings.Contains(media[1].form["media"], "attach://stream.jpg") {
			t.Errorf("wrong upload: %v", media[1].form)
		}
		for _, r := range f.api.requests("") {
			if r.form["reply_markup"] != `{"inline_keyboard":[]}` || r.form["message_id"] != "7" {
				t.Errorf("%s: wrong form %v", r.method, r.form)
			}
		}
	})
}

func TestPlaceholder(t *testing.T) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(placeholder))
	if err != nil || cfg.Width != 1280 || cfg.Height != 720 {
		t.Errorf("wrong placeholder: %+v, %v", cfg, err)
	}
}

// A post must never be sent twice when the first request may have been executed.
func TestSendIsNotRepeated(t *testing.T) {
	html := "<html>secret text</html>"
	for name, answer := range map[string]reply{
		"connection closed": {},
		"timeout":           {status: 200, body: okMessage, delay: time.Hour},
		"unreadable":        {status: 200, body: html},
		"no message":        {status: 200, body: okTrue},
		"no id":             {status: 200, body: `{"ok":true,"result":{}}`},
		"502 page":          {status: 502, body: html},
		"500 answer":        refusal(500, "Internal Server Error: secret text"),
		"redirect":          {status: 307},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, map[string][]reply{"sendPhoto": {answer}, "sendMessage": {answer}}, func(t *testing.T, f *fixture) {
				// The first call leaves an open connection to be reused: that is
				// when net/http may repeat requests.
				if _, err := f.BotUsername(t.Context()); err != nil {
					t.Fatal(err)
				}
				_, err := f.posts.Send(t.Context(), testChannel, domain.Post{}, domain.Image{})
				wantErr(t, err, domain.ErrOutcomeUnknown)
				_, err = f.Send(t.Context(), testUser, domain.Message{HTML: "x"})
				wantErr(t, err, domain.ErrOutcomeUnknown)
				advance(time.Minute)
				if got := f.api.requests(""); len(got) != 3 {
					t.Errorf("%d requests, want 3", len(got))
				}
			})
		})
	}
}

// The same scenario with an Idempotency-Key is repeated by net/http, which proves
// that TestSendIsNotRepeated would notice a repetition.
func TestTransportRepeatsOnlyIdempotentRequests(t *testing.T) {
	for key, want := range map[string]int{"": 1, "key": 2} {
		bubble(t, map[string][]reply{"sendPhoto": {{}}}, func(t *testing.T, f *fixture) {
			client := newHTTPClient(f.server.Client().Transport)
			for _, method := range []string{"getMe", "sendPhoto"} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.com/"+method,
					strings.NewReader("--b\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--b--\r\n"))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
				if key != "" {
					req.Header.Set("Idempotency-Key", key)
				}
				if resp, err := client.Do(req); err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}
			if got := len(f.api.requests("sendPhoto")); got != want {
				t.Errorf("key %q: %d requests, want %d", key, got, want)
			}
		})
	}
}

func TestSendIsNotRepeatedHTTP2(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fixture{api: &fakeAPI{t: t, replies: map[string][]reply{"sendPhoto": {{}}}}, health: &health{}, logs: &bytes.Buffer{}}
		protocol := 0
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			protocol = r.ProtoMajor
			f.api.ServeHTTP(w, r)
		}))
		server.EnableHTTP2 = true
		f.connect(t, server.Client().Transport, "https://example.com")
		if _, err := f.BotUsername(t.Context()); err != nil {
			t.Fatal(err)
		}
		_, err := f.posts.Send(t.Context(), testChannel, domain.Post{}, domain.Image{})
		wantErr(t, err, domain.ErrOutcomeUnknown)
		if n := len(f.api.requests("sendPhoto")); n != 1 || protocol != 2 {
			t.Errorf("%d requests over HTTP/%d", n, protocol)
		}
	})
}

func TestCancelledSend(t *testing.T) {
	bubble(t, map[string][]reply{"sendPhoto": {{status: 200, body: okMessage, delay: time.Hour}}}, func(t *testing.T, f *fixture) {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		_, err := f.posts.Send(ctx, testChannel, domain.Post{}, domain.Image{})
		wantErr(t, err, domain.ErrOutcomeUnknown)
		wantErr(t, err, context.Canceled)
		_, err = f.posts.Send(ctx, testChannel, domain.Post{}, domain.Image{})
		wantErr(t, err, domain.ErrTemporary)
		wantErr(t, err, context.Canceled)
		if len(f.api.requests("")) != 1 || len(f.health.errs) != 0 {
			t.Errorf("cancellation was reported or repeated: %v", f.health.errs)
		}
	})
}

func TestConnectionRefused(t *testing.T) {
	refused := &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
	for name, failures := range map[string]int{"recovers": 2, "stays down": 100} {
		t.Run(name, func(t *testing.T) {
			bubble(t, nil, func(t *testing.T, f *fixture) {
				dials := 0
				tr := f.server.Client().Transport.(*http.Transport)
				dial := tr.DialContext
				tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
					if dials++; dials <= failures {
						return nil, refused
					}
					return dial(ctx, network, address)
				}
				_, err := f.posts.Send(t.Context(), testChannel, domain.Post{}, domain.Image{})
				if failures == 2 {
					wantErr(t, err, nil)
					if dials != 3 || len(f.api.requests("sendPhoto")) != 1 {
						t.Errorf("%d dials", dials)
					}
					return
				}
				wantErr(t, err, domain.ErrTemporary)
				if errors.Is(err, domain.ErrOutcomeUnknown) || dials != maxRetries+1 || len(f.health.errs) != dials || f.health.errs[0] == nil {
					t.Errorf("err %v, %d dials, health %v", err, dials, f.health.errs)
				}
			})
		})
	}
}

func TestEditRetries(t *testing.T) {
	bubble(t, map[string][]reply{"editMessageCaption": {{}, {status: 502, body: "secret text"}, refusal(500, "x")}}, func(t *testing.T, f *fixture) {
		wantErr(t, f.posts.EditCaption(t.Context(), testRef, domain.Post{}), nil)
		got := f.api.requests("")
		if len(got) != 4 {
			t.Fatalf("%d requests", len(got))
		}
		if first, last := got[1].at.Sub(got[0].at), got[3].at.Sub(got[2].at); last <= first {
			t.Errorf("the delay does not grow: %v, %v", first, last)
		}
	})
	hang := reply{status: 200, body: okMessage, delay: time.Hour}
	bubble(t, map[string][]reply{"editMessageCaption": {hang, hang, hang, hang}}, func(t *testing.T, f *fixture) {
		start := time.Now()
		wantErr(t, f.posts.EditCaption(t.Context(), testRef, domain.Post{}), domain.ErrTemporary)
		if took := time.Since(start); took > retryBudget+time.Second {
			t.Errorf("took %v", took)
		}
	})
}

func TestRateLimited(t *testing.T) {
	t.Run("short pause", func(t *testing.T) {
		bubble(t, map[string][]reply{"sendPhoto": {tooMany("5")}}, func(t *testing.T, f *fixture) {
			_, err := f.posts.Send(t.Context(), testChannel, domain.Post{}, domain.Image{})
			wantErr(t, err, nil)
			got := f.api.requests("sendPhoto")
			if len(got) != 2 || got[1].at.Sub(got[0].at) < 5*time.Second {
				t.Errorf("wrong requests: %v", got)
			}
			if len(f.health.errs) != 1 || f.health.errs[0] != nil {
				t.Errorf("wrong health: %v", f.health.errs)
			}
		})
	})
	t.Run("long pause", func(t *testing.T) {
		bubble(t, map[string][]reply{"sendPhoto": {tooMany("300")}}, func(t *testing.T, f *fixture) {
			start := time.Now()
			for range 2 { // the second call is refused by the limiter
				_, err := f.posts.Send(t.Context(), testChannel, domain.Post{}, domain.Image{})
				var retry *domain.RetryAfterError
				if !errors.As(err, &retry) || retry.After != 300*time.Second {
					t.Errorf("got %v", err)
				}
			}
			if _, err := f.Send(t.Context(), testUser, domain.Message{}); err != nil {
				t.Errorf("another chat is affected: %v", err)
			}
			if time.Since(start) > time.Second || len(f.api.requests("sendPhoto")) != 1 {
				t.Error("the pause was not respected")
			}
			advance(300 * time.Second)
			_, err := f.posts.Send(t.Context(), testChannel, domain.Post{}, domain.Image{})
			wantErr(t, err, nil)
		})
	})
	t.Run("deadline", func(t *testing.T) {
		bubble(t, map[string][]reply{"sendPhoto": {tooMany("5")}}, func(t *testing.T, f *fixture) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err := f.posts.Send(ctx, testChannel, domain.Post{}, domain.Image{})
			wantErr(t, err, domain.ErrTemporary)
			if ctx.Err() != nil {
				t.Error("waited in vain")
			}
		})
	})
	t.Run("without chat", func(t *testing.T) {
		bubble(t, map[string][]reply{"answerCallbackQuery": {tooMany("5")}}, func(t *testing.T, f *fixture) {
			start := time.Now()
			done := make(chan error)
			go func() { done <- f.AnswerCallback(t.Context(), "id", "", false) }()
			synctest.Wait()
			_, err := f.Send(t.Context(), testUser, domain.Message{})
			wantErr(t, err, nil)
			if time.Since(start) < 5*time.Second {
				t.Error("other requests were not paused")
			}
			wantErr(t, <-done, nil)
		})
	})
	t.Run("repeated", func(t *testing.T) {
		bubble(t, map[string][]reply{"sendPhoto": {tooMany("20"), tooMany("20"), tooMany("20")}}, func(t *testing.T, f *fixture) {
			_, err := f.posts.Send(t.Context(), testChannel, domain.Post{}, domain.Image{})
			wantErr(t, err, domain.ErrTemporary)
			if n := len(f.api.requests("")); n != 2 {
				t.Errorf("%d requests", n)
			}
		})
	})
}

func TestLimiterRates(t *testing.T) {
	bubble(t, nil, func(t *testing.T, f *fixture) {
		var wg sync.WaitGroup
		for i := range 60 {
			wg.Go(func() { // 20 chats, 3 messages each
				if _, err := f.Send(t.Context(), int64(i%20+1), domain.Message{}); err != nil {
					t.Error(err)
				}
			})
			wg.Go(func() {
				if err := f.AnswerCallback(t.Context(), "id", "", false); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		got := f.api.requests("")
		if len(got) != 120 {
			t.Fatalf("%d requests", len(got))
		}
		last := map[string]time.Time{}
		for i, r := range got {
			if i >= 25 && r.at.Sub(got[i-25].at) < time.Second {
				t.Fatalf("more than 25 requests in a second at %d", i)
			}
			chat := r.form["chat_id"]
			if prev, ok := last[chat]; ok && chat != "" && r.at.Sub(prev) < time.Second {
				t.Fatalf("chat %s: %v between messages", chat, r.at.Sub(prev))
			}
			last[chat] = r.at
		}
		if total := got[119].at.Sub(got[0].at); total > 6*time.Second {
			t.Errorf("too slow: %v", total)
		}
	})
}

func TestLimiterForgetsChats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLimiter(Limits{})
		for id := range int64(100) {
			if err := l.wait(t.Context(), id+1); err != nil {
				t.Fatal(err)
			}
		}
		l.pause(1, time.Hour)
		advance(2 * sweepInterval)
		if err := l.wait(t.Context(), 500); err != nil {
			t.Fatal(err)
		}
		if len(l.chats) != 2 { // the paused chat and the new one
			t.Errorf("%d chats remembered", len(l.chats))
		}
	})
}

func TestLimiterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLimiter(Limits{ChatInterval: time.Hour})
		if err := l.wait(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for range 3 { // one waits for time, the others for their turn
			wg.Go(func() {
				if err := l.wait(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("got %v", err)
				}
			})
		}
		wg.Wait()
	})
}

func TestErrorMapping(t *testing.T) {
	send := func(ctx context.Context, f *fixture, chat int64) error {
		_, err := f.Send(ctx, chat, domain.Message{})
		return err
	}
	edit := func(ctx context.Context, f *fixture, chat int64) error {
		return f.Edit(ctx, chat, 7, domain.Message{})
	}
	remove := func(ctx context.Context, f *fixture, chat int64) error { return f.Delete(ctx, chat, 7) }
	tests := []struct {
		status        int
		description   string
		do            func(context.Context, *fixture, int64) error
		channel, user error
	}{
		{400, "Bad Request: message is not modified: specified new message content is the same", edit, nil, nil},
		{400, "Bad Request: message to edit not found", edit, domain.ErrPostNotFound, domain.ErrPostNotFound},
		{400, "Bad Request: MESSAGE_ID_INVALID", edit, domain.ErrPostNotFound, domain.ErrPostNotFound},
		{400, "Bad Request: message to delete not found", remove, domain.ErrPostNotFound, domain.ErrPostNotFound},
		{400, "Bad Request: message can't be deleted", remove, domain.ErrRejected, domain.ErrRejected},
		{403, "Forbidden: bot was kicked from the channel chat", send, domain.ErrNoRights, domain.ErrUserUnreachable},
		{403, "Forbidden: bot was blocked by the user", send, domain.ErrNoRights, domain.ErrUserUnreachable},
		{400, "Bad Request: chat not found", send, domain.ErrNoRights, domain.ErrUserUnreachable},
		{400, "Bad Request: not enough rights to send photos to the chat", send, domain.ErrNoRights, domain.ErrUserUnreachable},
		{400, "Bad Request: need administrator rights in the channel chat", send, domain.ErrNoRights, domain.ErrUserUnreachable},
		{400, "Bad Request: have no rights to send a message", send, domain.ErrNoRights, domain.ErrUserUnreachable},
		{400, "Bad Request: CHAT_WRITE_FORBIDDEN", send, domain.ErrNoRights, domain.ErrUserUnreachable},
		{400, "Bad Request: bot was kicked from the chat", send, domain.ErrNoRights, domain.ErrUserUnreachable},
		{400, "Bad Request: secret text", send, domain.ErrRejected, domain.ErrRejected},
		// The quoted part comes from the content of the message.
		{400, `Bad Request: can't parse entities: unsupported start tag "chat not found"`, send, domain.ErrRejected, domain.ErrRejected},
		{413, "Request Entity Too Large", send, domain.ErrRejected, domain.ErrRejected},
		{409, "Conflict", send, domain.ErrRejected, domain.ErrRejected},
		{401, "Unauthorized", send, errUnauthorized, errUnauthorized},
		{404, "Not Found", send, errUnauthorized, errUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.description, func(t *testing.T) {
			answers := []reply{refusal(tt.status, tt.description), refusal(tt.status, tt.description)}
			bubble(t, map[string][]reply{"sendMessage": answers, "editMessageText": answers, "deleteMessage": answers}, func(t *testing.T, f *fixture) {
				wantErr(t, tt.do(t.Context(), f, testChannel), tt.channel)
				wantErr(t, tt.do(t.Context(), f, testUser), tt.user)
				if n := len(f.api.requests("")); n != 2 {
					t.Errorf("%d requests", n)
				}
				if len(f.health.errs) != 0 {
					t.Errorf("a refusal was reported: %v", f.health.errs)
				}
				if tt.status == 401 && !strings.Contains(f.logs.String(), `"event":"telegram_unauthorized"`) {
					t.Error("not logged")
				}
			})
		})
	}
}

func TestRemove(t *testing.T) {
	tooOld := refusal(400, "Bad Request: message can't be deleted")
	noRights := refusal(400, "Bad Request: not enough rights to delete a message")
	kicked := refusal(403, "Forbidden: bot is not a member of the channel chat")
	gone := refusal(400, "Bad Request: message to delete not found")
	tests := []struct {
		name         string
		remove, edit []reply
		want         domain.RemoveResult
		err          error
	}{
		{"deleted", nil, nil, domain.PostDeleted, nil},
		{"already gone", []reply{gone}, nil, "", domain.ErrPostNotFound},
		{"response lost, then gone", []reply{{}, gone}, nil, domain.PostDeleted, nil},
		{"too old", []reply{tooOld}, nil, domain.PostClosed, nil},
		{"no right to delete", []reply{noRights}, nil, domain.PostClosed, nil},
		{"closed before", []reply{tooOld}, []reply{refusal(400, "Bad Request: message is not modified")}, domain.PostClosed, nil},
		{"kicked", []reply{kicked}, []reply{kicked}, "", domain.ErrNoRights},
		{"gone before edit", []reply{tooOld}, []reply{refusal(400, "Bad Request: message to edit not found")}, "", domain.ErrPostNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, map[string][]reply{"deleteMessage": tt.remove, "editMessageCaption": tt.edit}, func(t *testing.T, f *fixture) {
				got, err := f.posts.Remove(t.Context(), testRef)
				wantErr(t, err, tt.err)
				if got != tt.want {
					t.Errorf("got %q, want %q", got, tt.want)
				}
				if got == domain.PostClosed {
					form := f.api.requests("editMessageCaption")[0].form
					if form["caption"] != "Стрим завершён" || form["reply_markup"] != `{"inline_keyboard":[]}` {
						t.Errorf("wrong edit: %v", form)
					}
				}
			})
		})
	}
}

func memberReply(fields string) reply {
	return reply{status: 200, body: `{"ok":true,"result":{"user":{"id":1000,"is_bot":false,"first_name":"x"},` + fields + `}}`}
}

func TestMember(t *testing.T) {
	all := domain.ChatMember{Admin: true, CanPost: true, CanEdit: true, CanDelete: true}
	tests := []struct {
		name           string
		answer         reply
		want           domain.ChatMember
		err, botAbsent error
	}{
		{"owner", memberReply(`"status":"creator"`), all, nil, nil},
		{"admin", memberReply(`"status":"administrator","can_post_messages":true,"can_edit_messages":true,"can_delete_messages":true`), all, nil, nil},
		{"weak admin", memberReply(`"status":"administrator","can_post_messages":true`), domain.ChatMember{Admin: true, CanPost: true}, nil, nil},
		{"member", memberReply(`"status":"member"`), domain.ChatMember{}, nil, nil},
		{"restricted", memberReply(`"status":"restricted"`), domain.ChatMember{}, nil, nil},
		{"left", memberReply(`"status":"left"`), domain.ChatMember{}, nil, domain.ErrNoRights},
		{"kicked", memberReply(`"status":"kicked"`), domain.ChatMember{}, nil, domain.ErrNoRights},
		{"unknown user", refusal(400, "Bad Request: user not found"), domain.ChatMember{}, nil, domain.ErrNoRights},
		{"invalid participant", refusal(400, "Bad Request: PARTICIPANT_ID_INVALID"), domain.ChatMember{}, nil, domain.ErrNoRights},
		{"no access", refusal(400, "Bad Request: member list is inaccessible"), domain.ChatMember{}, domain.ErrNoRights, domain.ErrNoRights},
		{"bot is not there", refusal(403, "Forbidden: bot is not a member of the channel chat"), domain.ChatMember{}, domain.ErrNoRights, domain.ErrNoRights},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, map[string][]reply{"getChatMember": {tt.answer, tt.answer}}, func(t *testing.T, f *fixture) {
				got, err := f.Member(t.Context(), testChannel, testUser)
				wantErr(t, err, tt.err)
				if got != tt.want {
					t.Errorf("got %+v", got)
				}
				got, err = f.BotMember(t.Context(), testChannel)
				wantErr(t, err, tt.botAbsent)
				if got != tt.want {
					t.Errorf("bot: got %+v", got)
				}
				ids := f.api.requests("getChatMember")
				if ids[0].form["user_id"] != "1000" || ids[1].form["user_id"] != "42" {
					t.Error("wrong users")
				}
			})
		})
	}
}

func TestBotUsernameIsCached(t *testing.T) {
	bubble(t, map[string][]reply{"getMe": {refusal(400, "x")}}, func(t *testing.T, f *fixture) {
		_, err := f.BotUsername(t.Context())
		wantErr(t, err, domain.ErrRejected)
		for range 3 {
			if name, err := f.BotUsername(t.Context()); err != nil || name != "example_bot" {
				t.Errorf("got %q, %v", name, err)
			}
		}
		if n := len(f.api.requests("getMe")); n != 2 {
			t.Errorf("%d requests", n)
		}
	})
}

func TestMessages(t *testing.T) {
	bubble(t, nil, func(t *testing.T, f *fixture) {
		ctx := t.Context()
		msg := domain.Message{HTML: "<b>x</b>", Keyboard: domain.Keyboard{{{Text: "A", Data: "a:1"}, {Text: "B", URL: "https://example.com"}}}}
		id, err := f.Send(ctx, testUser, msg)
		if err != nil || id != 7 {
			t.Fatalf("got %d, %v", id, err)
		}
		wantErr(t, f.Edit(ctx, testUser, 7, msg), nil)
		_, err = f.RequestChannel(ctx, testUser, domain.ChannelRequest{Text: "Choose", ButtonText: "Channel", CancelText: "Cancel", RequestID: 5})
		wantErr(t, err, nil)
		_, err = f.HideKeyboard(ctx, testUser, "Done")
		wantErr(t, err, nil)
		wantErr(t, f.AnswerCallback(ctx, "cb", "text", true), nil)

		got := f.api.requests("")
		for _, r := range got[:4] {
			if r.form["parse_mode"] != "HTML" || r.form["link_preview_options"] != `{"is_disabled":true}` || r.form["chat_id"] != "1000" {
				t.Errorf("%s: wrong form %v", r.method, r.form)
			}
		}
		buttons := `{"inline_keyboard":[[{"text":"A","callback_data":"a:1"},{"text":"B","url":"https://example.com"}]]}`
		if got[0].form["reply_markup"] != buttons || got[1].form["reply_markup"] != buttons {
			t.Errorf("wrong buttons: %v", got[0].form)
		}
		var keyboard struct {
			Keyboard [][]struct {
				Text        string
				RequestChat map[string]any `json:"request_chat"`
			}
			Resize  bool `json:"resize_keyboard"`
			OneTime bool `json:"one_time_keyboard"`
		}
		if err := json.Unmarshal([]byte(got[2].form["reply_markup"]), &keyboard); err != nil {
			t.Fatal(err)
		}
		if !keyboard.Resize || !keyboard.OneTime || len(keyboard.Keyboard) != 2 || keyboard.Keyboard[1][0].Text != "Cancel" || keyboard.Keyboard[1][0].RequestChat != nil {
			t.Fatalf("wrong keyboard: %+v", keyboard)
		}
		chat := keyboard.Keyboard[0][0].RequestChat
		if chat["request_id"] != 5.0 || chat["chat_is_channel"] != true || chat["request_title"] != true {
			t.Errorf("wrong request: %v", chat)
		}
		for _, who := range []string{"user_administrator_rights", "bot_administrator_rights"} {
			rights, _ := chat[who].(map[string]any)
			for _, right := range []string{"can_post_messages", "can_edit_messages", "can_delete_messages"} {
				if rights[right] != true {
					t.Errorf("%s: no %s", who, right)
				}
			}
			if rights["can_promote_members"] != false {
				t.Errorf("%s: excessive rights %v", who, rights)
			}
		}
		if got[3].form["reply_markup"] != `{"remove_keyboard":true}` || got[4].form["show_alert"] != "true" || got[4].form["text"] != "text" {
			t.Errorf("wrong forms: %v, %v", got[3].form, got[4].form)
		}
	})
}

func TestNilOptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, &fakeAPI{t: t, replies: map[string][]reply{"getMe": {{}}}})
		b, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithServerURL("http://example.com"), bot.WithHTTPClient(time.Minute, server.Client()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := New(Options{Bot: b}).BotUsername(t.Context()); err != nil {
			t.Error(err)
		}
	})
}
