package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	maxCodeLen  = 2048
	maxStateLen = 256
	maxLinkLen  = 256

	cookiePath   = "/oauth/"
	cookieMaxAge = 30 * 60
)

// Reasons of the login_rejected event.
const (
	rejectBadRequest = "bad_request"
	rejectOrigin     = "cross_origin"
	rejectUnknown    = "unknown"
	rejectExpired    = "expired"
	rejectBrowser    = "browser_mismatch"
	rejectProvider   = "provider_mismatch"
	rejectNotOwner   = "not_owner"
	rejectDisabled   = "disabled"
)

// reject refuses a request. Rejections without a known sign-in can be produced
// by anyone in any number, so they are logged only at the debug level.
func (s *Server) reject(w http.ResponseWriter, r *http.Request, login domain.Login, status int, reason string, p page) {
	level := slog.LevelDebug
	if login.ProfileID != 0 {
		level = slog.LevelWarn
	}
	s.log.LogAttrs(r.Context(), level, "sign-in rejected", append(loginAttrs("login_rejected", login),
		slog.String("reason", reason), slog.Int("status", status))...)
	s.renderResult(w, r, status, p)
}

func (s *Server) storeFailed(w http.ResponseWriter, r *http.Request, login domain.Login, err error) {
	s.log.LogAttrs(r.Context(), slog.LevelError, "sign-in data is unavailable",
		append(loginAttrs("login_store_failed", login), logging.Err(err))...)
	s.renderResult(w, r, http.StatusServiceUnavailable, pageInternal)
}

func (s *Server) renderResult(w http.ResponseWriter, r *http.Request, status int, p page) {
	p.BotURL = s.botURL(r.Context())
	s.render(w, status, p)
}

func loginAttrs(event string, login domain.Login) []slog.Attr {
	attrs := []slog.Attr{logging.Event(event)}
	if login.ProfileID != 0 {
		attrs = append(attrs, slog.String("provider", string(login.Provider)), logging.Profile(login.ProfileID))
	}
	return attrs
}

// authorize checks that the creator of the sign-in still owns the profile and
// returns the profile name. It renders a page and returns false otherwise.
func (s *Server) authorize(ctx context.Context, w http.ResponseWriter, r *http.Request, login domain.Login) (string, bool) {
	role, err := s.opts.Members.Role(ctx, login.ProfileID, login.TelegramID)
	if errors.Is(err, domain.ErrNotFound) || err == nil && role != domain.RoleOwner {
		s.reject(w, r, login, http.StatusForbidden, rejectNotOwner, pageNotOwner)
		return "", false
	}
	if err != nil {
		s.storeFailed(w, r, login, err)
		return "", false
	}
	profile, err := s.opts.Profiles.Profile(ctx, login.ProfileID)
	if errors.Is(err, domain.ErrNotFound) {
		s.reject(w, r, login, http.StatusNotFound, rejectUnknown, pageUnknown)
		return "", false
	}
	if err != nil {
		s.storeFailed(w, r, login, err)
		return "", false
	}
	return profileName(profile), true
}

// openLink finds the sign-in of a /connect address without changing it.
func (s *Server) openLink(ctx context.Context, w http.ResponseWriter, r *http.Request) (login domain.Login, profile string, ok bool) {
	code := r.PathValue("code")
	if code == "" || len(code) > maxLinkLen {
		s.reject(w, r, login, http.StatusBadRequest, rejectBadRequest, pageBadRequest)
		return login, "", false
	}
	login, err := s.opts.Logins.LoginByLink(ctx, domain.HashCode(code))
	if err != nil {
		s.linkFailed(w, r, login, err)
		return login, "", false
	}
	if login.Provider == domain.ProviderDonatty && !s.opts.Donatty.Enabled() {
		s.reject(w, r, login, http.StatusServiceUnavailable, rejectDisabled, pageDisabled)
		return login, "", false
	}
	profile, ok = s.authorize(ctx, w, r, login)
	return login, profile, ok
}

func (s *Server) linkFailed(w http.ResponseWriter, r *http.Request, login domain.Login, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		s.reject(w, r, login, http.StatusNotFound, rejectUnknown, pageUnknown)
	case errors.Is(err, domain.ErrExpired):
		s.reject(w, r, login, http.StatusGone, rejectExpired, pageExpired)
	default:
		s.storeFailed(w, r, login, err)
	}
}

func (s *Server) showLink(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), storeTimeout)
	defer cancel()
	login, profile, ok := s.openLink(ctx, w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Security-Policy", contentPolicy(formTargets(login.Provider)))
	s.render(w, http.StatusOK, confirmPage(login.Provider, profile))
}

func (s *Server) startLogin(w http.ResponseWriter, r *http.Request) {
	if err := s.csrf.Check(r); err != nil {
		s.reject(w, r, domain.Login{}, http.StatusForbidden, rejectOrigin, pageForeign)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), storeTimeout)
	defer cancel()
	login, _, ok := s.openLink(ctx, w, r)
	if !ok {
		return
	}
	state, browser := domain.NewCode(), domain.NewCode()
	start := domain.LoginStart{StateHash: domain.HashCode(state), BrowserHash: domain.HashCode(browser)}
	if login.Provider == domain.ProviderDonatty {
		start.CodeVerifier = domain.NewCode()
	}
	login, err := s.opts.Logins.StartLogin(ctx, domain.HashCode(r.PathValue("code")), start)
	if err != nil {
		s.linkFailed(w, r, login, err)
		return
	}
	target := ""
	if login.Provider == domain.ProviderDonatty {
		target = s.opts.Donatty.AuthorizeURL(state, start.CodeVerifier)
	} else {
		target = s.opts.Twitch.AuthorizeURL(state)
	}
	setCookie(w, state, browser, cookieMaxAge)
	s.log.LogAttrs(ctx, slog.LevelInfo, "sign-in started", loginAttrs("login_started", login)...)
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// cookieName is different for every sign-in, so parallel tabs do not overwrite
// each other's cookies. It is derived from the state and does not reveal it.
func cookieName(state string) string { return "__Secure-login-" + domain.HashCode(state)[:16] }

func setCookie(w http.ResponseWriter, state, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName(state), Value: value, Path: cookiePath, MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, // Lax is sent on the return from the service
	})
}

// browserHash returns an empty string, which never matches, if there is no
// cookie or it is ambiguous.
func browserHash(r *http.Request, state string) string {
	cookies := r.CookiesNamed(cookieName(state))
	if len(cookies) != 1 || cookies[0].Value == "" {
		return ""
	}
	return domain.HashCode(cookies[0].Value)
}

type callbackQuery struct {
	state string
	// Exactly one of code and failure is set.
	code    string
	failure string
}

func parseCallback(raw string) (q callbackQuery, ok bool) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return q, false
	}
	for name, field := range map[string]struct {
		dst *string
		max int
	}{"state": {&q.state, maxStateLen}, "code": {&q.code, maxCodeLen}, "error": {&q.failure, maxStateLen}} {
		v, present := values[name]
		if !present {
			continue
		}
		if len(v) != 1 || v[0] == "" || len(v[0]) > field.max {
			return callbackQuery{}, false
		}
		*field.dst = v[0]
	}
	return q, q.state != "" && (q.code == "") != (q.failure == "")
}

// callback handles the return from a service. From the moment the sign-in is
// taken from the store, closing the tab does not interrupt it: the code is
// one-time and Donatty tokens would be lost.
func (s *Server) callback(provider domain.Provider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet { // the route also matches HEAD
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		q, ok := parseCallback(r.URL.RawQuery)
		if !ok {
			s.reject(w, r, domain.Login{}, http.StatusBadRequest, rejectBadRequest, pageBadRequest)
			return
		}
		base := context.WithoutCancel(r.Context())
		login, profile, ok := s.finishLogin(base, w, r, q)
		if !ok {
			return
		}
		if login.Provider != provider {
			s.notifyFailure(base, login, domain.LoginInvalid)
			s.reject(w, r, login, http.StatusBadRequest, rejectProvider, failurePage(login.Provider, profile, domain.LoginInvalid))
			return
		}
		if q.failure != "" {
			reason := domain.LoginUnavailable
			if q.failure == "access_denied" {
				reason = domain.LoginDenied
			}
			s.fail(base, w, r, login, profile, reason, nil)
			return
		}
		s.connect(base, w, r, login, profile, q.code)
	}
}

// finishLogin takes the sign-in from the store. The owner is not notified of
// failures here: the browser is not verified, and the page explains what to do.
func (s *Server) finishLogin(base context.Context, w http.ResponseWriter, r *http.Request, q callbackQuery) (login domain.Login, profile string, ok bool) {
	ctx, cancel := context.WithTimeout(base, storeTimeout)
	defer cancel()
	login, err := s.opts.Logins.FinishLogin(ctx, domain.HashCode(q.state), browserHash(r, q.state))
	setCookie(w, q.state, "", -1)
	switch {
	case errors.Is(err, domain.ErrBrowserMismatch):
		s.reject(w, r, login, http.StatusForbidden, rejectBrowser, pageBrowser)
		return login, "", false
	case err != nil:
		s.linkFailed(w, r, login, err)
		return login, "", false
	}
	profile, ok = s.authorize(ctx, w, r, login)
	return login, profile, ok
}

// connect exchanges the code and passes the account to the bot.
func (s *Server) connect(base context.Context, w http.ResponseWriter, r *http.Request, login domain.Login, profile, code string) {
	verifier := login.CodeVerifier
	login.CodeVerifier = "" // the rest of the bot does not need it

	ctx, cancel := context.WithTimeout(base, exchangeTimeout)
	defer cancel()
	var account string
	var save func(context.Context) error
	var err error
	if login.Provider == domain.ProviderDonatty {
		var a domain.DonattyAccount
		a, err = s.opts.Donatty.Connect(ctx, login.ProfileID, code, verifier)
		account = a.DisplayName
		save = func(ctx context.Context) error { return s.opts.Events.DonattyConnected(ctx, login, a) }
	} else {
		var u domain.TwitchUser
		u, err = s.opts.Twitch.Identify(ctx, code)
		account = u.Login
		save = func(ctx context.Context) error { return s.opts.Events.TwitchConnected(ctx, login, u) }
	}
	if err != nil {
		s.fail(base, w, r, login, profile, failureReason(err), err)
		return
	}
	saveCtx, cancelSave := context.WithTimeout(base, eventsTimeout)
	defer cancelSave()
	if err := save(saveCtx); err != nil {
		s.log.LogAttrs(base, slog.LevelError, "sign-in result was not saved",
			append(loginAttrs("login_save_failed", login), logging.Err(err))...)
		s.renderResult(w, r, http.StatusInternalServerError, notSavedPage(login.Provider, profile, account))
		return
	}
	s.log.LogAttrs(base, slog.LevelInfo, "sign-in completed", loginAttrs("login_completed", login)...)
	s.renderResult(w, r, http.StatusOK, successPage(login.Provider, profile, account))
}

func failureReason(err error) domain.LoginFailure {
	switch {
	case errors.Is(err, domain.ErrDonattyLimit):
		return domain.LoginLimit
	case errors.Is(err, domain.ErrDonattyAccountUsed):
		return domain.LoginAccountUsed
	case errors.Is(err, domain.ErrTemporary), errors.Is(err, domain.ErrOutcomeUnknown),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return domain.LoginUnavailable
	default:
		return domain.LoginInvalid
	}
}

// fail tells the owner and the visitor why the service was not connected.
func (s *Server) fail(base context.Context, w http.ResponseWriter, r *http.Request, login domain.Login, profile string, reason domain.LoginFailure, err error) {
	status, level := http.StatusBadGateway, slog.LevelWarn
	switch reason {
	case domain.LoginDenied: // a normal choice of the visitor
		status, level = http.StatusOK, slog.LevelInfo
	case domain.LoginLimit, domain.LoginAccountUsed:
		status = http.StatusConflict
	case domain.LoginUnavailable:
		status = http.StatusServiceUnavailable
	}
	attrs := append(loginAttrs("login_failed", login), slog.String("reason", string(reason)), slog.Int("status", status))
	if err != nil {
		attrs = append(attrs, logging.Err(err))
	}
	s.log.LogAttrs(base, level, "sign-in failed", attrs...)
	s.notifyFailure(base, login, reason)
	s.renderResult(w, r, status, failurePage(login.Provider, profile, reason))
}

// notifyFailure has its own time limit: the exchange may have used up its one.
func (s *Server) notifyFailure(base context.Context, login domain.Login, reason domain.LoginFailure) {
	ctx, cancel := context.WithTimeout(base, eventsTimeout)
	defer cancel()
	login.CodeVerifier = ""
	s.opts.Events.LoginFailed(ctx, login, reason)
}
