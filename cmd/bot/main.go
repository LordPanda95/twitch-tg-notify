// Command bot publishes Telegram posts about Twitch streams.
package main

import (
	"context"
	"fmt"
	"os"
	_ "time/tzdata" // the container image may have no time zones

	"github.com/LordPanda95/twitch-tg-notify/internal/config"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
	"github.com/LordPanda95/twitch-tg-notify/internal/storage"
)

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, logging.Clean(err))
		os.Exit(1)
	}
}

// run is completed at the delivery stage, when all components exist.
func run(ctx context.Context) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	log := logging.Component(logging.New(os.Stdout, cfg.LogLevel, cfg.LogFormat), "main")
	store, err := storage.Open(ctx, storage.Options{Path: cfg.DatabasePath, BackupDir: cfg.BackupDir, Key: cfg.Key()})
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	log.Info("storage is ready", logging.Event("storage_ready"))
	return store.Close()
}
