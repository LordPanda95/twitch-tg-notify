package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/LordPanda95/twitch-tg-notify/internal/config"
	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/donatty"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
	"github.com/LordPanda95/twitch-tg-notify/internal/menu"
	"github.com/LordPanda95/twitch-tg-notify/internal/monitor"
	"github.com/LordPanda95/twitch-tg-notify/internal/operator"
	"github.com/LordPanda95/twitch-tg-notify/internal/publisher"
	"github.com/LordPanda95/twitch-tg-notify/internal/storage"
	"github.com/LordPanda95/twitch-tg-notify/internal/twitch"
	"github.com/LordPanda95/twitch-tg-notify/internal/web"
)

const (
	pollTimeout    = time.Minute
	recoverTimeout = 30 * time.Second
	// shutdownTimeout must be shorter than stop_grace_period in compose.yaml. What
	// is not finished by then is recovered at the next start, as after a crash.
	shutdownTimeout = 35 * time.Second
)

// network replaces external services in tests.
type network struct {
	telegramURL string
	twitch      http.RoundTripper
}

// lateNotifier breaks the cycle: the monitor writes to people through the menu,
// and the menu controls posts through the monitor.
type lateNotifier struct{ domain.ProfileNotifier }

// component works until its context is cancelled.
type component struct {
	name string
	run  func(context.Context) error
}

// run starts the bot and works until ctx is cancelled or a component fails.
func run(ctx context.Context, getenv func(string) string, out io.Writer, net network) error {
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
	base := logging.New(out, cfg.LogLevel, cfg.LogFormat)
	log := logging.Component(base, "main")
	log.Info("bot is starting", logging.Event("bot_starting"), slog.String("version", version))

	store, err := storage.Open(ctx, storage.Options{Path: cfg.DatabasePath, BackupDir: cfg.BackupDir, Key: cfg.Key()})
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	log.Info("storage is ready", logging.Event("storage_ready"))
	defer func() {
		if err := store.Close(); err != nil {
			log.Error("storage was not closed", logging.Event("storage_close_failed"), logging.Err(err))
		}
	}()

	components, closePanel, err := build(ctx, cfg, store, base, net)
	if err != nil {
		return err
	}
	err = supervise(ctx, components, func() {
		log.Info("bot is stopping", logging.Event("bot_stopping"))
	})
	closePanel()
	if err != nil {
		return err
	}
	log.Info("bot stopped", logging.Event("bot_stopped"))
	return nil
}

// build connects the components. Nothing runs yet, except the recovery of
// interrupted Donatty exchanges, which must come before new ones.
func build(ctx context.Context, cfg config.Config, store *storage.Store, base *slog.Logger, net network) ([]component, func(), error) {
	log := logging.Component(base, "main")
	health := operator.NewHealth(nil)
	notifier := &lateNotifier{}

	var handle func(context.Context, *models.Update)
	options := []bot.Option{
		bot.WithSkipGetMe(), // the bot starts even if Telegram is down
		bot.WithHTTPClient(pollTimeout, newPollClient(publisher.NewHTTPClient(), health, log)),
		bot.WithAllowedUpdates(bot.AllowedUpdates{models.AllowedUpdateMessage, models.AllowedUpdateCallbackQuery, models.AllowedUpdateMyChatMember}),
		bot.WithErrorsHandler(libraryErrors(log)),
		bot.WithDefaultHandler(func(ctx context.Context, _ *bot.Bot, u *models.Update) {
			defer recoverUpdate(log)
			handle(ctx, u)
		}),
	}
	if net.telegramURL != "" {
		options = append(options, bot.WithServerURL(net.telegramURL))
	}
	telegram, err := bot.New(cfg.TelegramToken.Reveal(), options...)
	if err != nil {
		return nil, nil, fmt.Errorf("create telegram client: %w", err)
	}
	messenger := publisher.New(publisher.Options{Bot: telegram, Health: health, Logger: base})
	posts := messenger.Posts()

	streams := twitch.New(twitch.Options{
		ClientID: cfg.TwitchClientID, ClientSecret: cfg.TwitchClientSecret.Reveal(),
		RedirectURL: cfg.PublicURL + "/oauth/twitch/callback", Health: health, Logger: base, Transport: net.twitch,
	})
	donations := donatty.New(donatty.Options{
		ClientID: cfg.DonattyClientID, ClientSecret: cfg.DonattyClientSecret.Reveal(),
		RedirectURL: cfg.PublicURL + "/oauth/donatty/callback", MaxConnections: cfg.DonattyMaxConns,
		Store: store, Notifier: notifier, Health: health, Logger: base,
	})
	control := monitor.New(monitor.Options{
		Streams: streams, Goals: donations, Publisher: posts, Rights: messenger, Store: store, Profiles: store,
		Errors: store, Notifier: notifier, FormatGoal: publisher.FormatGoal,
		PollInterval: cfg.PollInterval, UpdateInterval: cfg.PostUpdateInterval, OfflineConfirmations: cfg.OfflineConfirmations,
		Logger: base,
	})
	panel := operator.New(operator.Options{
		OperatorID: cfg.OperatorTelegramID, Messenger: messenger, Posts: control, Store: store, Profiles: store, Members: store,
		Connections: store, States: store, Notifier: notifier, Backup: store, Health: health,
		Version: version, DonattyLimit: cfg.DonattyMaxConns, Timezone: cfg.Timezone, Logger: base,
	})
	ui := menu.New(menu.Options{
		Messenger: messenger, Publisher: posts, Posts: control, Profiles: store, Members: store, Logins: store, States: store,
		Connections: store, Donatty: donations, Operator: panel, NewProfiles: panel, PublicURL: cfg.PublicURL,
		Limits:       domain.ProfileLimits{Total: cfg.MaxProfiles, PerUser: cfg.MaxProfilesPerUser},
		DonattyLimit: cfg.DonattyMaxConns, Logger: base,
	})
	notifier.ProfileNotifier = ui
	handle = ui.HandleUpdate

	pages := web.New(web.Options{
		PublicURL: cfg.PublicURL, Listen: cfg.HTTPListen, BotUsername: messenger.BotUsername,
		Logins: store, Profiles: store, Members: store, Twitch: streams, Donatty: donations, Events: ui,
		Health: func(ctx context.Context) error {
			_, err := store.AppState(ctx, domain.StateLastBackupAt)
			return err
		},
		Logger: base,
	})
	jobs := operator.NewJobs(panel, operator.JobOptions{
		Donatty: donations, Logins: store, FreeSpace: func() (uint64, error) { return freeSpace(filepath.Dir(cfg.DatabasePath)) },
	})

	recovery, cancel := context.WithTimeout(ctx, recoverTimeout)
	defer cancel()
	if err := donations.Recover(recovery); err != nil { // repeated by jobs
		log.Warn("donatty was not recovered", logging.Event("donatty_recover_failed"), logging.Err(err))
	}
	return []component{
		{"web", pages.Run},
		{"monitor", control.Run},
		{"jobs", jobs.Run},
		{"telegram", func(ctx context.Context) error { telegram.Start(ctx); return nil }},
	}, panel.Close, nil
}

var errShutdownTimeout = errors.New("unfinished work was interrupted")

// supervise runs the components. When ctx is cancelled or one of them stops, it
// stops the rest and lets them finish what they have started.
func supervise(ctx context.Context, components []component, stopping func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed []error
	)
	for _, c := range components {
		wg.Go(func() {
			err := c.run(ctx)
			if err == nil && ctx.Err() == nil {
				err = errors.New("stopped unexpectedly")
			}
			if err != nil {
				mu.Lock()
				failed = append(failed, fmt.Errorf("%s: %w", c.name, err))
				mu.Unlock()
			}
			cancel()
		})
	}
	<-ctx.Done()
	stopping()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	limit := time.NewTimer(shutdownTimeout)
	defer limit.Stop()
	select {
	case <-done:
	case <-limit.C:
		mu.Lock()
		failed = append(failed, errShutdownTimeout)
		mu.Unlock()
	}
	mu.Lock()
	defer mu.Unlock()
	return errors.Join(failed...)
}

// recoverUpdate keeps the bot alive: Telegram would deliver the same update
// again after a restart. The value may contain anything, so only its type is logged.
func recoverUpdate(log *slog.Logger) {
	if v := recover(); v != nil {
		log.Error("update handler panicked", logging.Event("update_panic"),
			slog.String("type", fmt.Sprintf("%T", v)), slog.String("stack", string(debug.Stack())))
	}
}

func freeSpace(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, fmt.Errorf("read free space: %w", err)
	}
	return st.Bavail * uint64(st.Bsize), nil // #nosec G115 -- a block size is positive
}
