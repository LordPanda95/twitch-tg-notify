// Package publisher talks to Telegram: it renders and manages posts in channels
// and exchanges messages with users.
package publisher

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/go-telegram/bot"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	requestTimeout = 10 * time.Second
	uploadTimeout  = 30 * time.Second
	// retryBudget bounds the time spent on failed attempts and delays between them.
	retryBudget = 15 * time.Second
	firstDelay  = 500 * time.Millisecond
	maxRetries  = 4
)

// Limits overrides the rate limits, zero values mean the limits of the specification.
type Limits struct {
	GlobalInterval time.Duration
	ChatInterval   time.Duration
}

// Options configures a Client.
type Options struct {
	Bot *bot.Bot
	// Health may be nil.
	Health domain.HealthReporter
	// Logger may be nil.
	Logger *slog.Logger
	Limits Limits
}

// Client implements domain.Messenger, and Posts returns its domain.Publisher. They
// are separate types because both interfaces have a method Send. All requests of
// one Client share a rate limiter, so a process must have a single Client per bot.
type Client struct {
	bot    *bot.Bot
	health domain.HealthReporter
	log    *slog.Logger
	limits *limiter

	meMu sync.Mutex
	me   identity
}

type identity struct {
	id       int64
	username string
}

var (
	_ domain.Publisher = (*Posts)(nil)
	_ domain.Messenger = (*Client)(nil)
)

// New creates a Client.
func New(opts Options) *Client {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Client{
		bot:    opts.Bot,
		health: opts.Health,
		log:    logging.Component(log, "publisher"),
		limits: newLimiter(opts.Limits),
	}
}

// Posts returns the publisher of posts, which shares the limiter with c.
func (c *Client) Posts() *Posts { return &Posts{c: c} }

// request is one Telegram API call.
type request struct {
	method string
	// chatID is zero if the call is not tied to a chat.
	chatID  int64
	timeout time.Duration
	// once forbids repeating the call if it may have been executed.
	once bool
	// deletes makes "not found" a success after an attempt with a lost response.
	deletes bool
	// do must build its parameters anew: it may be called several times.
	do func(ctx context.Context) error
}

// call performs a request under the rate limiter with the allowed retries.
// The returned errors never contain texts of Telegram, net/http or the library.
func (c *Client) call(ctx context.Context, r request) error {
	var (
		paused  time.Duration // total pause requested by Telegram
		spent   time.Duration // failed attempts and delays
		retries int
		lost    bool // an earlier attempt may have been executed
	)
	for {
		if err := c.limits.wait(ctx, r.chatID); err != nil {
			if ctx.Err() != nil {
				err = fmt.Errorf("%w: %w", domain.ErrTemporary, err)
			}
			return methodError(r.method, err)
		}
		timeout := r.timeout
		if retries > 0 && !r.once {
			timeout = min(timeout, retryBudget-spent)
		}
		started := time.Now()
		res := c.attempt(ctx, r, timeout)
		took := time.Since(started)
		c.report(ctx, res)

		switch res.kind {
		case kindOK:
			return nil
		case kindLimited:
			c.limits.pause(r.chatID, res.retryAfter)
			c.log.Warn("telegram asked to slow down", logging.Event("telegram_rate_limited"),
				"method", r.method, "retry_after_ms", res.retryAfter.Milliseconds())
			paused += res.retryAfter
			if paused > maxPause || !worthWaiting(ctx, res.retryAfter) {
				return methodError(r.method, &domain.RetryAfterError{After: res.retryAfter})
			}
			continue
		case kindLost:
			if r.once {
				return c.failed(ctx, r, res, took, domain.ErrOutcomeUnknown)
			}
			lost = true
		case kindNotSent:
		default:
			return c.refused(r, res, took, lost)
		}

		delay := firstDelay << retries
		spent += took + delay
		retries++
		if ctx.Err() != nil || retries > maxRetries || spent >= retryBudget {
			return c.failed(ctx, r, res, took, domain.ErrTemporary)
		}
		if err := sleep(ctx, delay); err != nil {
			return c.failed(ctx, r, res, took, domain.ErrTemporary)
		}
	}
}

func (c *Client) attempt(ctx context.Context, r request, timeout time.Duration) result {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ctx, tr := withTrace(ctx)
	err := r.do(ctx)
	return classify(err, tr, ctx.Err() != nil)
}

// report tells whether Telegram is available. Refusals say nothing about that.
func (c *Client) report(ctx context.Context, res result) {
	if c.health == nil {
		return
	}
	switch res.kind {
	case kindOK:
		c.health.Report(domain.ServiceTelegram, nil)
	case kindLost, kindNotSent:
		if ctx.Err() != context.Canceled {
			c.health.Report(domain.ServiceTelegram, errUnavailable)
		}
	}
}
