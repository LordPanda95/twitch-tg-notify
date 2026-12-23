package twitch

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	requestTimeout  = 10 * time.Second
	maxAttempts     = 3
	firstRetryDelay = 500 * time.Millisecond
	// maxRateLimitWait is the longest rate limit waited for inside a call.
	maxRateLimitWait     = 5 * time.Second
	defaultRateLimitWait = time.Second
	maxAPIResponse       = 2 << 20
)

var (
	errTimeout   = errors.New("request timed out")
	errNetwork   = errors.New("network failure")
	errMalformed = fmt.Errorf("malformed response: %w", domain.ErrTemporary)
	errTooLarge  = errors.New("response is too large")
)

// statusError is an unexpected HTTP status. The body is never included.
type statusError struct{ code int }

func (e *statusError) Error() string { return "unexpected status " + strconv.Itoa(e.code) }

// Is reports server failures as temporary.
func (e *statusError) Is(target error) bool {
	return target == domain.ErrTemporary && e.code >= http.StatusInternalServerError
}

func hasStatus(err error, code int) bool {
	var se *statusError
	return errors.As(err, &se) && se.code == code
}

type request struct {
	url string
	// form makes the request a POST.
	form url.Values
	// bearer is the token for Helix requests.
	bearer string
	limit  int64
	// once forbids repeating the request.
	once bool
	// cdn marks requests to the image CDN: its state says nothing about the API,
	// and its successes would hide an outage of the API from Health.
	cdn bool
	// decode parses a successful response. Its error means a malformed response.
	decode func([]byte) error
}

// send performs a request with retries and reports the final result to Health.
func (c *Client) send(ctx context.Context, r request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		err := c.attempt(ctx, r)
		if err == nil {
			c.report(r, nil)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		delay, retry := retryDelay(err, attempt)
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
			retry = false
		}
		if r.once || !retry {
			c.report(r, err)
			return err
		}
		c.log.WarnContext(ctx, "request will be retried", logging.Event(eventRequestRetried), "attempt", attempt, logging.Err(err))
		if err := c.sleep(ctx, delay); err != nil {
			return err
		}
	}
}

func retryDelay(err error, attempt int) (time.Duration, bool) {
	if attempt >= maxAttempts || !errors.Is(err, domain.ErrTemporary) {
		return 0, false
	}
	var limited *domain.RetryAfterError
	if errors.As(err, &limited) {
		return limited.After, limited.After <= maxRateLimitWait
	}
	delay := firstRetryDelay << (attempt - 1)
	return delay + rand.N(delay/2), true // #nosec G404 -- jitter needs no secure randomness
}

func (c *Client) report(r request, err error) {
	if c.health == nil || r.cdn {
		return
	}
	var limited *domain.RetryAfterError
	if err != nil && (!errors.Is(err, domain.ErrTemporary) || errors.As(err, &limited)) {
		return // Twitch answered, so it is available
	}
	c.health.Report(domain.ServiceTwitch, err)
}

func (c *Client) attempt(parent context.Context, r request) error {
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	method, body := http.MethodGet, io.Reader(nil)
	if r.form != nil {
		method, body = http.MethodPost, strings.NewReader(r.form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, r.url, body)
	if err != nil {
		return errors.New("invalid request address") // the cause contains the address
	}
	if r.form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if r.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+r.bearer)
		req.Header.Set("Client-Id", c.clientID)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return networkError(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return &domain.RetryAfterError{After: c.rateLimitWait(resp.Header)}
	case resp.StatusCode != http.StatusOK:
		return &statusError{code: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, r.limit+1))
	if err != nil {
		return networkError(ctx, err)
	}
	if int64(len(data)) > r.limit {
		return errTooLarge
	}
	if r.decode == nil {
		return nil
	}
	return r.decode(data)
}

func (c *Client) rateLimitWait(h http.Header) time.Duration {
	reset, err := strconv.ParseInt(h.Get("Ratelimit-Reset"), 10, 64)
	if err != nil {
		return defaultRateLimitWait
	}
	// The bucket refills gradually, so a past reset time still needs a pause.
	return max(time.Unix(reset, 0).Sub(c.now()), defaultRateLimitWait)
}

// networkError keeps only causes known to be safe: other errors of net/http
// may quote addresses and parts of the response.
func networkError(ctx context.Context, err error) error {
	err = logging.StripURL(err)
	var (
		netErr  net.Error
		opErr   *net.OpError
		certErr *tls.CertificateVerificationError
	)
	cause := errNetwork
	switch {
	case ctx.Err() != nil, errors.As(err, &netErr) && netErr.Timeout():
		// Not wrapped: callers would take context.DeadlineExceeded for their own.
		cause = errTimeout
	case errors.As(err, &opErr):
		cause = opErr
	case errors.As(err, &certErr):
		cause = certErr
	case errors.Is(err, io.ErrUnexpectedEOF):
		cause = io.ErrUnexpectedEOF
	case errors.Is(err, io.EOF):
		cause = io.EOF
	}
	return fmt.Errorf("%w: %w", domain.ErrTemporary, cause)
}
