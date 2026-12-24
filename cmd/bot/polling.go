package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

// pollMargin is added to the time Telegram may hold a getUpdates request.
const pollMargin = 15 * time.Second

// pollClient watches getUpdates requests, which the library makes itself: sets
// their timeout, reports availability and logs changes. Other requests pass through.
type pollClient struct {
	next   bot.HttpClient
	health domain.HealthReporter
	log    *slog.Logger

	mu    sync.Mutex
	state string
}

func newPollClient(next bot.HttpClient, health domain.HealthReporter, log *slog.Logger) *pollClient {
	return &pollClient{next: next, health: health, log: log}
}

const (
	pollWorks        = "works"
	pollUnavailable  = "unavailable"
	pollUnauthorized = "the bot token is rejected"
	pollConflict     = "another instance uses the same bot token"
	pollRejected     = "rejected"
)

// Do implements bot.HttpClient.
func (c *pollClient) Do(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, "/getUpdates") {
		return c.next.Do(req)
	}
	ctx, cancel := context.WithTimeout(req.Context(), pollTimeout+pollMargin)
	resp, err := c.next.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		if req.Context().Err() == nil {
			c.report(pollUnavailable, 0)
		}
		return nil, err
	}
	resp.Body = cancelBody{resp.Body, cancel}
	switch code := resp.StatusCode; {
	case code == http.StatusOK:
		c.report(pollWorks, code)
	case code == http.StatusUnauthorized, code == http.StatusNotFound:
		c.report(pollUnauthorized, code)
	case code == http.StatusConflict:
		c.report(pollConflict, code)
	case code >= http.StatusInternalServerError:
		c.report(pollUnavailable, code)
	default:
		c.report(pollRejected, code)
	}
	return resp, nil
}

func (c *pollClient) report(state string, status int) {
	switch state {
	case pollWorks:
		c.health.Report(domain.ServiceTelegram, nil)
	case pollUnavailable:
		c.health.Report(domain.ServiceTelegram, domain.ErrTemporary)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if state == c.state {
		return
	}
	c.state = state
	if state == pollWorks {
		c.log.Info("telegram updates are received", logging.Event("telegram_polling_started"))
		return
	}
	c.log.Error("telegram updates are not received", logging.Event("telegram_polling_failed"),
		slog.String("reason", state), slog.Int("status", status))
}

// cancelBody releases the timeout when the body is read.
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

// libraryErrors logs updates that could not be decoded. Failed requests are
// logged by pollClient. Texts of the library contain whole updates.
func libraryErrors(log *slog.Logger) bot.ErrorsHandler {
	return func(err error) {
		var (
			syntax *json.SyntaxError
			typed  *json.UnmarshalTypeError
		)
		if errors.As(err, &syntax) || errors.As(err, &typed) {
			log.Warn("telegram answer was not decoded", logging.Event("telegram_decode_failed"))
		}
	}
}
