package publisher

import (
	"net"
	"net/http"
	"time"

	"github.com/go-telegram/bot"

	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

// NewHTTPClient returns the client for bot.WithHTTPClient.
//
// It never repeats a request that may have been executed. The bot library sets
// Request.GetBody, which lets net/http send a body again, but for a POST without
// an Idempotency-Key header net/http does so only when nothing was written to the
// connection (HTTP/1) or when the server stated that it had not processed the
// stream (HTTP/2 GOAWAY and REFUSED_STREAM). Redirects 307 and 308 would repeat
// the body as well, so they are not followed.
//
// There is no overall timeout: polling sets its own on the server side, and all
// methods of Client use a context.
func NewHTTPClient() bot.HttpClient {
	return newHTTPClient(&http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 90 * time.Second, // longer than polling and uploads
		MaxIdleConnsPerHost:   10,
		// Close idle connections before the server does: a request sent into a
		// connection that is being closed has an unknown outcome.
		IdleConnTimeout: 30 * time.Second,
	})
}

func newHTTPClient(rt http.RoundTripper) bot.HttpClient {
	return httpClient{&http.Client{
		Transport:     rt,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type httpClient struct{ client *http.Client }

// Do records the status for classify and removes the address, which contains the
// token, from errors.
func (c httpClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, logging.StripURL(err)
	}
	if t, ok := req.Context().Value(traceKey{}).(*trace); ok {
		t.status.Store(int64(resp.StatusCode))
	}
	return resp, nil
}
