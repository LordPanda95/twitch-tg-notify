// Package config reads and validates environment variables.
package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Secret is a string that never appears in logs or formatted output.
type Secret string

const redacted = "[redacted]"

// String hides the value from fmt.
func (Secret) String() string { return redacted }

// GoString hides the value from %#v.
func (Secret) GoString() string { return redacted }

// LogValue hides the value from slog.
func (Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalText hides the value from encoders.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// Reveal returns the actual value.
func (s Secret) Reveal() string { return string(s) }

// Config is the validated configuration of the bot.
type Config struct {
	TelegramToken        Secret
	OperatorTelegramID   int64
	TwitchClientID       string
	TwitchClientSecret   Secret
	DonattyClientID      string
	DonattyClientSecret  Secret
	DonattyMaxConns      int
	PublicURL            string
	HTTPListen           string
	EncryptionKey        Secret
	MaxProfiles          int
	MaxProfilesPerUser   int
	PollInterval         time.Duration
	PostUpdateInterval   time.Duration
	OfflineConfirmations int
	DatabasePath         string
	BackupDir            string
	Timezone             *time.Location
	LogLevel             slog.Level
	LogFormat            string
}

// DonattyEnabled reports whether a Donatty application is configured.
func (c Config) DonattyEnabled() bool { return c.DonattyClientID != "" }

// Key returns the decoded encryption key.
func (c Config) Key() []byte {
	key, _ := hex.DecodeString(c.EncryptionKey.Reveal()) // validated by Load
	return key
}

type loader struct {
	getenv func(string) string
	errs   []error
}

// Load reads the configuration. The error lists every wrong variable by name
// and never contains values.
func Load(getenv func(string) string) (Config, error) {
	l := &loader{getenv: getenv}
	c := Config{
		TelegramToken:        Secret(l.required("TELEGRAM_BOT_TOKEN")),
		OperatorTelegramID:   int64(l.integer("OPERATOR_TELEGRAM_ID", 0, 0, 1<<53)),
		TwitchClientID:       l.required("TWITCH_CLIENT_ID"),
		TwitchClientSecret:   Secret(l.required("TWITCH_CLIENT_SECRET")),
		DonattyClientID:      l.str("DONATTY_CLIENT_ID", ""),
		DonattyClientSecret:  Secret(l.str("DONATTY_CLIENT_SECRET", "")),
		DonattyMaxConns:      l.integer("DONATTY_MAX_CONNECTIONS", 10, 0, 1_000_000),
		PublicURL:            l.publicURL("PUBLIC_URL"),
		HTTPListen:           l.str("HTTP_LISTEN", ":8080"),
		EncryptionKey:        Secret(l.key("ENCRYPTION_KEY")),
		MaxProfiles:          l.integer("MAX_PROFILES", 100, 1, 100),
		MaxProfilesPerUser:   l.integer("MAX_PROFILES_PER_USER", 5, 1, 100),
		PollInterval:         l.seconds("POLL_INTERVAL_SECONDS", 60, 10, 3600),
		PostUpdateInterval:   l.seconds("POST_UPDATE_INTERVAL_SECONDS", 300, 30, 86400),
		OfflineConfirmations: l.integer("OFFLINE_CONFIRMATIONS", 12, 1, 1000),
		DatabasePath:         l.str("DATABASE_PATH", "/data/bot.db"),
		BackupDir:            l.str("BACKUP_DIR", "/data/backups"),
		LogFormat:            l.str("LOG_FORMAT", "json"),
	}
	if (c.DonattyClientID == "") != (c.DonattyClientSecret == "") {
		l.fail("DONATTY_CLIENT_ID", "must be set together with DONATTY_CLIENT_SECRET")
	}
	if c.LogFormat != "json" && c.LogFormat != "text" {
		l.fail("LOG_FORMAT", "must be json or text")
	}
	if err := c.LogLevel.UnmarshalText([]byte(l.str("LOG_LEVEL", "INFO"))); err != nil {
		l.fail("LOG_LEVEL", "must be DEBUG, INFO, WARN or ERROR")
	}
	var err error
	if c.Timezone, err = time.LoadLocation(l.str("APP_TIMEZONE", "Europe/Moscow")); err != nil {
		l.fail("APP_TIMEZONE", "is not a known time zone")
	}
	if err := errors.Join(l.errs...); err != nil {
		return Config{}, fmt.Errorf("load config: %w", err)
	}
	return c, nil
}

func (l *loader) fail(name, problem string) {
	l.errs = append(l.errs, fmt.Errorf("%s %s", name, problem))
}

func (l *loader) str(name, def string) string {
	if v := strings.TrimSpace(l.getenv(name)); v != "" {
		return v
	}
	return def
}

func (l *loader) required(name string) string {
	v := l.str(name, "")
	if v == "" {
		l.fail(name, "is required")
	}
	return v
}

func (l *loader) integer(name string, def, minimum, maximum int) int {
	v := l.str(name, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < minimum || n > maximum {
		l.fail(name, fmt.Sprintf("must be a number from %d to %d", minimum, maximum))
		return def
	}
	return n
}

func (l *loader) seconds(name string, def, minimum, maximum int) time.Duration {
	return time.Duration(l.integer(name, def, minimum, maximum)) * time.Second
}

func (l *loader) publicURL(name string) string {
	v := l.required(name)
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || v != "https://"+u.Host {
		l.fail(name, "must look like https://bot.example.com without a trailing slash")
	}
	return v
}

func (l *loader) key(name string) string {
	v := l.required(name)
	if v == "" {
		return ""
	}
	if b, err := hex.DecodeString(v); err != nil || len(b) != 32 {
		l.fail(name, "must be 64 hexadecimal characters")
	}
	return v
}
