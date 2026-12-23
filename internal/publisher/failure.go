package publisher

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-telegram/bot"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

var (
	errUnavailable  = errors.New("telegram is unavailable")
	errUnauthorized = errors.New("telegram rejected the bot token")
	// errAbsent means the user is not in the chat.
	errAbsent = errors.New("not a chat member")
)

// defaultRetryAfter is used when Telegram does not say how long to wait.
const defaultRetryAfter = time.Second

const methodMember = "getChatMember"

type kind int

const (
	kindOK kind = iota
	kindLimited
	// kindNotSent: the request certainly did not reach Telegram.
	kindNotSent
	// kindLost: the request may have been executed. A 5xx belongs here too: a
	// gateway answers 502 or 504 when it stops waiting for a backend that may
	// still finish the job.
	kindLost
	kindForbidden
	kindBadRequest
	kindUnauthorized
)

type result struct {
	kind       kind
	retryAfter time.Duration
	status     int
	// description is the lower-cased answer of Telegram. It is only compared with
	// known texts and never leaves the package.
	description string
}

// trace records how far a request got.
type trace struct {
	connected atomic.Bool
	written   atomic.Bool
	status    atomic.Int64
}

type traceKey struct{}

func withTrace(ctx context.Context) (context.Context, *trace) {
	t := &trace{}
	ctx = context.WithValue(ctx, traceKey{}, t)
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		// net/http looks for another connection only if the previous attempt was
		// not executed, see NewHTTPClient, so the record starts over.
		GetConn: func(string) {
			t.connected.Store(false)
			t.written.Store(false)
		},
		GotConn: func(httptrace.GotConnInfo) { t.connected.Store(true) },
		// Without complete headers the server cannot execute a request, and the
		// body is always written after this call.
		WroteHeaders: func() { t.written.Store(true) },
	}), t
}

// maybeSent errs on the side of "sent": an interrupted request may still be on
// its way from the connection's goroutine.
func (t *trace) maybeSent(interrupted bool) bool {
	return t.written.Load() || interrupted && t.connected.Load()
}

func classify(err error, t *trace, interrupted bool) result {
	res := result{status: int(t.status.Load())}
	var (
		limited *bot.TooManyRequestsError
		migrate *bot.MigrateError
	)
	switch {
	case err == nil:
		res.kind = kindOK
	case errors.As(err, &limited):
		res.kind = kindLimited
		res.retryAfter = max(time.Duration(limited.RetryAfter)*time.Second, defaultRetryAfter)
	case errors.Is(err, bot.ErrorForbidden):
		res.kind = kindForbidden
	case errors.Is(err, bot.ErrorUnauthorized), errors.Is(err, bot.ErrorNotFound):
		// Telegram answers 404 to a malformed token.
		res.kind = kindUnauthorized
	case errors.Is(err, bot.ErrorBadRequest):
		res.kind = kindBadRequest
		// Quoted parts repeat our own content, which is untrusted.
		text, _, _ := strings.Cut(err.Error(), `"`)
		res.description = strings.ToLower(text)
	case errors.As(err, &migrate), errors.Is(err, bot.ErrorConflict):
		res.kind = kindBadRequest
	case res.status == http.StatusTooManyRequests:
		res.kind = kindLimited
		res.retryAfter = defaultRetryAfter
	case res.status >= 400 && res.status < 500:
		res.kind = kindBadRequest
	case t.maybeSent(interrupted):
		res.kind = kindLost
	default:
		res.kind = kindNotSent
	}
	return res
}

// Texts are compared in lower case. The Bot API has no error codes for them.
var (
	textsNotModified = []string{"message is not modified", "message_not_modified"}
	textsNotFound    = []string{"message to edit not found", "message to delete not found", "message_id_invalid"}
	textsNoAccess    = []string{
		"not enough rights", "need administrator rights", "have no rights", "chat not found",
		"bot was kicked", "bot is not a member", "chat_write_forbidden", "chat_admin_required",
		"channel_private", "member list is inaccessible", "user_is_blocked", "peer_id_invalid",
		"input_user_deactivated",
	}
	textsAbsent = []string{"user not found", "participant_id_invalid", "user_not_participant"}
)

func containsAny(s string, texts []string) bool {
	for _, t := range texts {
		if strings.Contains(s, t) {
			return true
		}
	}
	return false
}

// refused turns an answer of Telegram into an error of the domain.
func (c *Client) refused(r request, res result, took time.Duration, lost bool) error {
	switch {
	case res.kind == kindUnauthorized:
		c.log.Error("telegram rejected the bot token", logging.Event("telegram_unauthorized"),
			"method", r.method, "status", res.status, logging.Since(took))
		return methodError(r.method, errUnauthorized)
	case containsAny(res.description, textsNotModified):
		return nil
	case containsAny(res.description, textsNotFound):
		if r.deletes && lost {
			return nil // removed by the attempt whose response was lost
		}
		return methodError(r.method, domain.ErrPostNotFound)
	case r.method == methodMember && containsAny(res.description, textsAbsent):
		return methodError(r.method, errAbsent)
	case r.chatID != 0 && (res.kind == kindForbidden || containsAny(res.description, textsNoAccess)):
		if r.chatID > 0 {
			return methodError(r.method, domain.ErrUserUnreachable)
		}
		return methodError(r.method, domain.ErrNoRights)
	}
	c.log.Warn("telegram rejected a request", logging.Event("telegram_request_rejected"),
		"method", r.method, "status", res.status, logging.Since(took))
	return methodError(r.method, domain.ErrRejected)
}

// failed reports a request that got no usable answer.
func (c *Client) failed(ctx context.Context, r request, res result, took time.Duration, reason error) error {
	err := methodError(r.method, reason)
	if cause := ctx.Err(); cause != nil {
		err = fmt.Errorf("%w: %w", err, cause)
	}
	c.log.Warn("telegram request failed", logging.Event("telegram_request_failed"),
		"method", r.method, "status", res.status, logging.Since(took), logging.Err(err))
	return err
}

func methodError(method string, err error) error { return fmt.Errorf("telegram %s: %w", method, err) }
