// Package web serves the sign-in pages of Twitch and Donatty and /healthz.
package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

// A callback takes at most storeTimeout + exchangeTimeout + eventsTimeout plus
// usernameTimeout, writeTimeout must be longer.
const (
	storeTimeout    = 10 * time.Second
	exchangeTimeout = 60 * time.Second
	eventsTimeout   = 15 * time.Second
	usernameTimeout = 3 * time.Second
	writeTimeout    = 95 * time.Second

	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	idleTimeout       = 60 * time.Second
	shutdownTimeout   = 30 * time.Second
	maxHeaderBytes    = 16 << 10

	healthTimeout = 2 * time.Second
	healthTTL     = time.Second
	usernameRetry = 30 * time.Second
	busyLogPeriod = 10 * time.Second

	// Connect pages and callbacks have separate limits: opening pages in bulk
	// must not break sign-ins that are already under way.
	maxConcurrent = 32
)

// Profiles reads profiles.
type Profiles interface {
	Profile(ctx context.Context, profileID int64) (domain.Profile, error)
}

// Members reads roles, ErrNotFound means there is no role.
type Members interface {
	Role(ctx context.Context, profileID, telegramID int64) (domain.Role, error)
}

// Options configures the server. Every field except Health is required.
type Options struct {
	// PublicURL is the external address, https and without a trailing slash.
	PublicURL string
	// Listen is the internal address, for example ":8080".
	Listen string
	// BotUsername is called until it succeeds once, then the name is remembered.
	BotUsername func(context.Context) (string, error)
	Logins      domain.LoginStore
	Profiles    Profiles
	Members     Members
	Twitch      domain.TwitchAuth
	Donatty     domain.DonattyAuth
	Events      domain.LoginEvents
	// Health reports whether the bot works, nil means it always does.
	Health func(context.Context) error
	// Logger must not have the component field yet.
	Logger *slog.Logger
}

// Server serves the web pages.
type Server struct {
	opts    Options
	log     *slog.Logger
	now     func() time.Time
	csrf    *http.CrossOriginProtection
	handler http.Handler

	username struct {
		sync.Mutex
		url     string
		retryAt time.Time
	}
	health struct {
		sync.Mutex
		ok        bool
		checkedAt time.Time
	}
	busy struct {
		sync.Mutex
		logAt time.Time
	}
}

// New creates a server.
func New(opts Options) *Server {
	s := &Server{
		opts: opts,
		log:  logging.Component(opts.Logger, "web"),
		now:  time.Now,
		csrf: http.NewCrossOriginProtection(),
	}
	// Browsers without Sec-Fetch-Site are checked by Origin against Host, which
	// a proxy may rewrite. The public address is always right.
	if err := s.csrf.AddTrustedOrigin(opts.PublicURL); err != nil {
		s.log.Error("public address is not an origin", logging.Event("web_bad_public_url"))
	}
	connects, callbacks := make(chan struct{}, maxConcurrent), make(chan struct{}, maxConcurrent)
	mux := http.NewServeMux()
	mux.Handle("GET /connect/{code}", s.limit(connects, s.showLink))
	mux.Handle("POST /connect/{code}", s.limit(connects, s.startLogin))
	mux.Handle("GET /oauth/twitch/callback", s.limit(callbacks, s.callback(domain.ProviderTwitch)))
	mux.Handle("GET /oauth/donatty/callback", s.limit(callbacks, s.callback(domain.ProviderDonatty)))
	mux.Handle("GET /privacy", s.limit(connects, s.privacy))
	mux.HandleFunc("GET /healthz", s.healthz)
	s.handler = s.wrap(mux)
	return s
}

// Handler returns the handler of all routes.
func (s *Server) Handler() http.Handler { return s.handler }

// Run listens until ctx is cancelled and then lets started requests finish.
func (s *Server) Run(ctx context.Context) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.opts.Listen)
	if err != nil {
		return fmt.Errorf("listen http: %w", err)
	}
	return s.serve(ctx, ln)
}

func (s *Server) serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:                      s.handler,
		ReadHeaderTimeout:            readHeaderTimeout,
		ReadTimeout:                  readTimeout,
		WriteTimeout:                 writeTimeout,
		IdleTimeout:                  idleTimeout,
		MaxHeaderBytes:               maxHeaderBytes,
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     log.New(errorWriter{s.log}, "", 0),
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	s.log.Info("web server started", logging.Event("web_started"))
	select {
	case err := <-served:
		return fmt.Errorf("serve http: %w", err)
	case <-ctx.Done():
	}
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(stop); err != nil {
		_ = srv.Close()
		return fmt.Errorf("shut down http: %w", err)
	}
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve http: %w", err)
	}
	s.log.Info("web server stopped", logging.Event("web_stopped"))
	return nil
}

// errorWriter passes internal messages of net/http to slog.
type errorWriter struct{ log *slog.Logger }

const maxErrorText = 200

func (e errorWriter) Write(b []byte) (int, error) {
	text, _, _ := strings.Cut(string(b), "\n")
	if len(text) > maxErrorText {
		text = strings.ToValidUTF8(text[:maxErrorText], "")
	}
	e.log.Warn("http server error", logging.Event("web_server_error"), logging.Err(errors.New(text)))
	return len(b), nil
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap supports http.ResponseController.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// wrap sets the common headers, recovers from panics and logs requests. The
// path and the query contain codes, so only the route pattern is logged.
func (s *Server) wrap(next http.Handler) http.Handler {
	policy := contentPolicy("'none'")
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		h := rw.Header()
		h.Set("Content-Security-Policy", policy)
		h.Set("Cache-Control", "no-store")
		// With no-referrer browsers send "Origin: null" on the form, and those
		// without Sec-Fetch-Site would fail the cross-origin check. Other sites
		// get no referrer with same-origin either.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Robots-Tag", "noindex, nofollow")

		w := &statusWriter{ResponseWriter: rw}
		start := s.now()
		defer func() {
			if v := recover(); v != nil {
				if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(v)
				}
				// The value may contain anything, its type and the stack are enough.
				s.log.Error("request handler panicked", logging.Event("web_panic"), slog.String("route", r.Pattern),
					slog.String("type", fmt.Sprintf("%T", v)), slog.String("stack", string(debug.Stack())))
				if w.status == 0 {
					s.render(w, http.StatusInternalServerError, pageInternal)
				}
			}
			s.log.Debug("request served", logging.Event("web_request"), slog.String("route", r.Pattern),
				slog.Int("status", w.status), logging.Since(s.now().Sub(start)))
		}()
		next.ServeHTTP(w, r)
	})
}

// limit bounds the number of requests served at once. There is no limit by
// address: behind a proxy it is not trustworthy.
func (s *Server) limit(slots chan struct{}, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
			next(w, r)
		default:
			s.logBusy(r.Pattern)
			w.Header().Set("Retry-After", "5")
			s.render(w, http.StatusServiceUnavailable, pageBusy)
		}
	})
}

func (s *Server) logBusy(route string) {
	s.busy.Lock()
	defer s.busy.Unlock()
	if now := s.now(); !now.Before(s.busy.logAt) {
		s.busy.logAt = now.Add(busyLogPeriod)
		s.log.Warn("too many requests", logging.Event("web_overloaded"), slog.String("route", route))
	}
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if !s.healthy(r.Context()) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("unavailable"))
		return
	}
	_, _ = w.Write([]byte("ok"))
}

// healthy remembers the result for a second, so requests from outside do not
// load the database. A closed connection does not count as a failure.
func (s *Server) healthy(ctx context.Context) bool {
	if s.opts.Health == nil {
		return true
	}
	s.health.Lock()
	defer s.health.Unlock()
	if age := s.now().Sub(s.health.checkedAt); age >= 0 && age < healthTTL {
		return s.health.ok
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), healthTimeout)
	defer cancel()
	err := s.opts.Health(ctx)
	if err != nil {
		s.log.Warn("health check failed", logging.Event("health_check_failed"), logging.Err(err))
	}
	s.health.ok, s.health.checkedAt = err == nil, s.now()
	return s.health.ok
}

var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_]{3,64}$`)

// botURL returns an empty string while the name is unknown. It never makes
// several requests at once and does not repeat a failed one immediately.
func (s *Server) botURL(ctx context.Context) string {
	if !s.username.TryLock() {
		return ""
	}
	defer s.username.Unlock()
	if s.username.url != "" || s.now().Before(s.username.retryAt) {
		return s.username.url
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usernameTimeout)
	defer cancel()
	name, err := s.opts.BotUsername(ctx)
	name = strings.TrimPrefix(name, "@")
	if err == nil && !usernamePattern.MatchString(name) {
		err = errors.New("unexpected bot username")
	}
	if err != nil {
		s.username.retryAt = s.now().Add(usernameRetry)
		s.log.Warn("bot username is unknown", logging.Event("bot_username_failed"), logging.Err(err))
		return ""
	}
	s.username.url = "https://t.me/" + name
	return s.username.url
}
