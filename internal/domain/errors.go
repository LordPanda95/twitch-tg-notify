package domain

import (
	"errors"
	"fmt"
	"time"
)

// Errors shared by components. Implementations wrap them, callers use errors.Is.
var (
	ErrNotFound           = errors.New("not found")
	ErrForbidden          = errors.New("forbidden")
	ErrExpired            = errors.New("expired")
	ErrProfileLimit       = errors.New("profile limit reached")
	ErrUserProfileLimit   = errors.New("user profile limit reached")
	ErrRegistrationClosed = errors.New("registration closed")
	ErrAlreadyMember      = errors.New("already a member")
	ErrBrowserMismatch    = errors.New("login started in another browser")

	// ErrTemporary marks failures that may succeed on a later attempt.
	ErrTemporary = errors.New("temporary failure")

	// ErrPreviewNotReady means Twitch has no screenshot of the stream yet.
	ErrPreviewNotReady = errors.New("stream preview is not ready")

	// ErrNoGoal means the streamer has no active donation goal.
	ErrNoGoal = errors.New("no active goal")
	// ErrDonattyLimit means no more streamers can be connected.
	ErrDonattyLimit = errors.New("donatty connection limit reached")
	// ErrDonattyAccountUsed means the account works in another profile.
	ErrDonattyAccountUsed = errors.New("donatty account is used by another profile")
	// ErrReconnectRequired means access to Donatty is lost until a new login.
	ErrReconnectRequired = errors.New("donatty reconnect required")
	// ErrRefreshInProgress means another token exchange holds the connection.
	ErrRefreshInProgress = errors.New("token refresh in progress")

	// ErrOutcomeUnknown means a request was sent but its response was lost,
	// so the operation may or may not have been performed.
	ErrOutcomeUnknown = errors.New("request outcome unknown")
	// ErrPostNotFound means the message no longer exists in the channel.
	ErrPostNotFound = errors.New("post not found")
	// ErrNoRights means the bot lacks rights in the chat or was removed from it.
	ErrNoRights = errors.New("no rights in chat")
	// ErrUserUnreachable means the user blocked the bot or never started it.
	ErrUserUnreachable = errors.New("user unreachable")
	// ErrRejected means Telegram refused the content of a request.
	ErrRejected = errors.New("request rejected")

	ErrInvalidTemplate = errors.New("invalid template")
)

// RetryAfterError is returned when a service asks to wait. It matches ErrTemporary.
type RetryAfterError struct {
	After time.Duration
}

func (e *RetryAfterError) Error() string {
	return fmt.Sprintf("rate limited, retry after %s", e.After)
}

// Is reports a rate limit as a temporary failure.
func (e *RetryAfterError) Is(target error) bool { return target == ErrTemporary }

// TemplateError explains why a post template was rejected. It matches ErrInvalidTemplate.
type TemplateError struct {
	Problem TemplateProblem
	// Detail is the offending variable or tag, it is untrusted user input.
	Detail string
}

// TemplateProblem is a reason for rejecting a template.
type TemplateProblem string

// Template problems.
const (
	TemplateEmpty           TemplateProblem = "empty"
	TemplateTooLong         TemplateProblem = "too_long"
	TemplateUnknownVariable TemplateProblem = "unknown_variable"
	TemplateBadMarkup       TemplateProblem = "bad_markup"
)

func (e *TemplateError) Error() string { return "invalid template: " + string(e.Problem) }

// Is matches ErrInvalidTemplate.
func (e *TemplateError) Is(target error) bool { return target == ErrInvalidTemplate }
