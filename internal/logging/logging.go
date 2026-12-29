// Package logging configures structured logs and removes secrets from them.
package logging

import (
	"errors"
	"io"
	"log/slog"
	"net/url"
	"regexp"
	"time"
)

const timeFormat = "2006-01-02T15:04:05.000Z07:00"

var (
	urlPattern = regexp.MustCompile(`(?i)\b(?:https?|tg)://[^\s"'<>]+`)
	// Telegram bot tokens and Donatty tokens and secrets.
	tokenPattern = regexp.MustCompile(`\b\d{6,}:[A-Za-z0-9_-]{20,}|\bdnt_[A-Za-z]+_[A-Za-z0-9_-]+`)
	paramPattern = regexp.MustCompile(`(?i)\b(code|state|access_token|refresh_token|client_secret|code_verifier|token)=[^\s&"']+`)
)

// New creates a logger. Format is "json" or "text".
func New(w io.Writer, level slog.Leveler, format string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level, ReplaceAttr: replace}
	if format == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

// Component returns a logger with the component field.
func Component(l *slog.Logger, name string) *slog.Logger { return l.With("component", name) }

// Event is the constant name of an event, it must be listed in README.
func Event(name string) slog.Attr { return slog.String("event", name) }

// Profile is the profile_id field.
func Profile(id int64) slog.Attr { return slog.Int64("profile_id", id) }

// Err is the error field without URLs and tokens.
func Err(err error) slog.Attr {
	if err == nil {
		return slog.Attr{}
	}
	return slog.String("error", Clean(err))
}

// Since is the duration_ms field.
func Since(d time.Duration) slog.Attr { return slog.Int64("duration_ms", d.Milliseconds()) }

// Clean returns the error text without URLs, tokens and OAuth parameters.
func Clean(err error) string {
	if err == nil {
		return ""
	}
	return cleanString(err.Error())
}

// StripURL replaces *url.Error, which contains the full address, with its cause.
// Use it on errors of net/http before wrapping them.
func StripURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func cleanString(s string) string {
	s = urlPattern.ReplaceAllString(s, "[url]")
	s = tokenPattern.ReplaceAllString(s, "[token]")
	return paramPattern.ReplaceAllString(s, "$1=[redacted]")
}

func replace(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
		return slog.String(slog.TimeKey, a.Value.Time().UTC().Format(timeFormat))
	}
	switch a.Value.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(cleanString(a.Value.String()))
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok {
			a.Value = slog.StringValue(Clean(err))
		}
	}
	return a
}
