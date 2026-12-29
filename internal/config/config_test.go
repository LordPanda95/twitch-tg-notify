package config

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func validEnv() map[string]string {
	return map[string]string{
		"TELEGRAM_BOT_TOKEN":   "telegram-value",
		"TWITCH_CLIENT_ID":     "twitch-id",
		"TWITCH_CLIENT_SECRET": "twitch-value",
		"PUBLIC_URL":           "https://bot.example.com",
		"ENCRYPTION_KEY":       strings.Repeat("0a", 32),
	}
}

func load(env map[string]string) (Config, error) {
	return Load(func(name string) string { return env[name] })
}

func TestLoadDefaults(t *testing.T) {
	c, err := load(validEnv())
	if err != nil {
		t.Fatal(err)
	}
	if c.PollInterval != time.Minute || c.PostUpdateInterval != 5*time.Minute || c.OfflineConfirmations != 12 {
		t.Errorf("wrong intervals: %+v", c)
	}
	if c.MaxProfiles != 100 || c.MaxProfilesPerUser != 5 || c.DonattyMaxConns != 10 {
		t.Errorf("wrong limits: %+v", c)
	}
	if c.DonattyEnabled() || c.OperatorTelegramID != 0 {
		t.Error("optional features must be off")
	}
	if len(c.Key()) != 32 || c.Timezone.String() != "Europe/Moscow" {
		t.Error("wrong key or time zone")
	}
}

func TestLoadNamesMissingVariables(t *testing.T) {
	for name := range validEnv() {
		env := validEnv()
		delete(env, name)
		_, err := load(env)
		if err == nil || !strings.Contains(err.Error(), name+" is required") {
			t.Errorf("%s: got %v", name, err)
		}
		for _, v := range env {
			if err != nil && strings.Contains(err.Error(), v) {
				t.Errorf("%s: error leaks a value", name)
			}
		}
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	for name, values := range map[string][]string{
		"PUBLIC_URL":            {"http://bot.example.com", "https://bot.example.com/", "https://u:p@bot.example.com", "https://bot.example.com?a", "bot.example.com"},
		"ENCRYPTION_KEY":        {"badvalue", strings.Repeat("0a", 16)},
		"OPERATOR_TELEGRAM_ID":  {"badvalue", "-1"},
		"MAX_PROFILES":          {"0", "101"},
		"POLL_INTERVAL_SECONDS": {"0", "1.5"},
		"LOG_LEVEL":             {"badvalue"},
		"LOG_FORMAT":            {"badvalue"},
		"APP_TIMEZONE":          {"Bad/Value"},
		"DONATTY_CLIENT_ID":     {"badvalue"},
	} {
		for _, v := range values {
			env := validEnv()
			env[name] = v
			_, err := load(env)
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%s: got %v", name, v, err)
			} else if strings.Contains(err.Error(), "badvalue") {
				t.Errorf("%s: error leaks a value", name)
			}
		}
	}
}

func TestSecretsAreHidden(t *testing.T) {
	c, err := load(validEnv())
	if err != nil {
		t.Fatal(err)
	}
	js, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{fmt.Sprintf("%v %+v %#v %s", c, c, c, c.TelegramToken), string(js)} {
		for _, s := range []string{"telegram-value", "twitch-value", strings.Repeat("0a", 32)} {
			if strings.Contains(out, s) {
				t.Errorf("secret leaked: %s", s)
			}
		}
	}
}

// The example file lists every variable and contains no secrets.
func TestEnvExample(t *testing.T) {
	f, err := os.Open("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	env := map[string]string{}
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if k, v, ok := strings.Cut(sc.Text(), "="); ok && !strings.HasPrefix(k, "#") {
			env[k] = v
		}
	}
	seen := map[string]bool{}
	_, err = Load(func(name string) string { seen[name] = true; return env[name] })
	for name := range seen {
		if _, ok := env[name]; !ok {
			t.Errorf("%s is missing from .env.example", name)
		}
	}
	for _, name := range []string{"TELEGRAM_BOT_TOKEN", "TWITCH_CLIENT_ID", "TWITCH_CLIENT_SECRET", "ENCRYPTION_KEY"} {
		if env[name] != "" || err == nil || !strings.Contains(err.Error(), name+" is required") {
			t.Errorf("%s must be empty in .env.example", name)
		}
	}
}
