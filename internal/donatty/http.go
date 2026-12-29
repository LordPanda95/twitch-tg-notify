package donatty

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	connectTimeout = 5 * time.Second
	requestTimeout = 8 * time.Second
	// A lost response to an exchange costs the connection, so wait longer for it.
	exchangeTimeout = 20 * time.Second
	// callBudget limits all attempts of one operation together.
	callBudget = 15 * time.Second

	maxBody           = 1 << 20
	defaultRetryAfter = time.Minute
	maxRetryAfter     = time.Hour
	// shortWait is the longest rate limit waited out inside a call that would
	// otherwise be lost.
	shortWait = 5 * time.Second
)

var (
	retryDelays = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}

	errMalformed = errors.New("unexpected response")
)

// newHTTPClient returns a client that sends every request at most once.
// net/http repeats requests by itself only on reused connections and in
// HTTP/2, so both are off. Redirects would send tokens to another address.
func newHTTPClient(dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Client {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         dial,
			TLSHandshakeTimeout: connectTimeout,
			DisableKeepAlives:   true,
			Protocols:           protocols,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// transientError is a network failure or a 5xx response.
type transientError struct{ err error }

func (e *transientError) Error() string        { return e.err.Error() }
func (e *transientError) Unwrap() error        { return e.err }
func (e *transientError) Is(target error) bool { return target == domain.ErrTemporary }

// statusError is any other unsuccessful response. Code is a known OAuth error
// code or an empty string, so the text never contains remote data.
type statusError struct {
	status int
	code   string
}

func (e *statusError) Error() string {
	if e.code != "" {
		return fmt.Sprintf("status %d: %s", e.status, e.code)
	}
	return fmt.Sprintf("status %d", e.status)
}

func hasStatus(err error, statuses ...int) bool {
	var se *statusError
	if !errors.As(err, &se) {
		return false
	}
	for _, s := range statuses {
		if se.status == s {
			return true
		}
	}
	return false
}

const (
	codeInvalidGrant  = "invalid_grant"
	codeInvalidClient = "invalid_client"
)

func oauthCode(body []byte) string {
	var r struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &r) != nil {
		return ""
	}
	switch r.Error {
	case codeInvalidGrant, codeInvalidClient, "invalid_request", "unauthorized_client",
		"unsupported_grant_type", "invalid_scope":
		return r.Error
	}
	return ""
}

type request struct {
	method  string
	path    string
	form    url.Values // sent as the body
	bearer  string
	timeout time.Duration
}

// send makes one attempt and returns the body of a successful response. Sent is false
// only if no byte of the request could have reached the server.
func (c *Client) send(ctx context.Context, r request) (body []byte, sent bool, err error) {
	var gotConn atomic.Bool
	attempt, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	// A connection is handed over after TCP and TLS are established and before
	// anything is written to it.
	attempt = httptrace.WithClientTrace(attempt, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) },
	})

	status, header, body, err := c.roundTrip(attempt, r)
	sent = gotConn.Load()
	if err != nil {
		if ctx.Err() != nil {
			return nil, sent, ctx.Err()
		}
		err = &transientError{err: err}
		c.report(err)
		return nil, sent, err
	}
	switch {
	case status >= http.StatusOK && status < http.StatusMultipleChoices:
		c.report(nil)
		return body, sent, nil
	case status == http.StatusTooManyRequests:
		return nil, sent, &domain.RetryAfterError{After: retryAfter(header)}
	case status >= http.StatusInternalServerError:
		err = &transientError{err: &statusError{status: status}}
		c.report(err)
		return nil, sent, err
	}
	return nil, sent, &statusError{status: status, code: oauthCode(body)}
}

func (c *Client) roundTrip(ctx context.Context, r request) (int, http.Header, []byte, error) {
	var payload io.Reader
	if r.form != nil {
		payload = strings.NewReader(r.form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, r.method, c.opts.APIURL+r.path, payload)
	if err != nil {
		return 0, nil, nil, logging.StripURL(err)
	}
	req.GetBody = nil // without it net/http cannot send the body again
	req.Header.Set("Accept", "application/json")
	if r.form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if r.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+r.bearer)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, logging.StripURL(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("read response: %w", logging.StripURL(err))
	}
	if len(body) > maxBody {
		return 0, nil, nil, errors.New("response is too large")
	}
	return resp.StatusCode, resp.Header, body, nil
}

func (c *Client) report(err error) {
	if c.opts.Health != nil {
		c.opts.Health.Report(domain.ServiceDonatty, err)
	}
}

func retryAfter(h http.Header) time.Duration {
	seconds, err := strconv.ParseInt(strings.TrimSpace(h.Get("Retry-After")), 10, 64)
	if err != nil || seconds < 0 {
		return defaultRetryAfter
	}
	return time.Duration(min(max(seconds, 1), int64(maxRetryAfter/time.Second))) * time.Second
}

// sendRetrying is for requests that are safe to repeat. A rate limit no longer
// than maxWait is waited out.
func (c *Client) sendRetrying(ctx context.Context, r request, maxWait time.Duration) ([]byte, error) {
	r.timeout = requestTimeout
	for i := 0; ; i++ {
		body, _, err := c.send(ctx, r)
		if err == nil || i == len(retryDelays) {
			return body, err
		}
		var transient *transientError
		var limited *domain.RetryAfterError
		var delay time.Duration
		switch {
		case errors.As(err, &transient):
			delay = retryDelays[i]
		case errors.As(err, &limited) && limited.After <= maxWait:
			delay = limited.After
		default:
			return nil, err
		}
		if c.opts.Sleep(ctx, delay) != nil {
			return nil, err
		}
	}
}

func (c *Client) getJSON(ctx context.Context, path, access string, maxWait time.Duration, v any) error {
	body, err := c.sendRetrying(ctx, request{method: http.MethodGet, path: path, bearer: access}, maxWait)
	if err != nil {
		return err
	}
	if json.Unmarshal(body, v) != nil {
		return errMalformed // the cause may quote the body
	}
	return nil
}
