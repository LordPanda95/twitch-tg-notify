// Command bot publishes Telegram posts about Twitch streams.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // the container image may have no time zones

	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

// version is set by the linker.
var version = "dev"

const healthcheckTimeout = 4 * time.Second

func main() {
	var err error
	switch {
	case len(os.Args) == 1:
		err = serve()
	case len(os.Args) == 2 && os.Args[1] == "healthcheck":
		err = healthcheck(context.Background(), os.Getenv("HTTP_LISTEN"))
	default:
		err = fmt.Errorf("usage: %s [healthcheck]", "bot")
	}
	if err != nil {
		log := logging.Component(logging.New(os.Stdout, slog.LevelInfo, "json"), "main")
		log.Error("bot failed", logging.Event("bot_failed"), logging.Err(err))
		os.Exit(1)
	}
}

func serve() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // the second signal stops the bot at once
	return run(ctx, os.Getenv, os.Stdout, network{})
}

// healthcheck asks the web server of the same container.
func healthcheck(ctx context.Context, listen string) error {
	if listen == "" {
		listen = ":8080"
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("parse HTTP_LISTEN: %w", err)
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(ctx, healthcheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/healthz", nil) // #nosec G704 -- the address is set by the operator
	if err != nil {
		return fmt.Errorf("create health request: %w", err)
	}
	client := &http.Client{Transport: &http.Transport{}} // without a proxy
	resp, err := client.Do(req)                          // #nosec G704 -- the same
	if err != nil {
		return fmt.Errorf("check health: %w", logging.StripURL(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("check health: status %d", resp.StatusCode)
	}
	return nil
}
