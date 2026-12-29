package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestJSONRecord(t *testing.T) {
	var buf bytes.Buffer
	l := Component(New(&buf, slog.LevelInfo, "json"), "publisher")
	l.Info("post updated", Event("post_updated"), Profile(17), Since(182*time.Millisecond))
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["component"] != "publisher" || rec["event"] != "post_updated" || rec["profile_id"] != 17.0 || rec["duration_ms"] != 182.0 || rec["level"] != "INFO" {
		t.Errorf("wrong record: %v", rec)
	}
	ts, _ := rec["time"].(string)
	if _, err := time.Parse(time.RFC3339, ts); err != nil || !strings.HasSuffix(ts, "Z") {
		t.Errorf("wrong time %q", ts)
	}
}

func TestSecretsAreRemoved(t *testing.T) {
	token := "123456789:" + strings.Repeat("A", 35)
	donatty := "dnt_" + "rt_" + strings.Repeat("b", 30)
	err := fmt.Errorf("send: %w", &url.Error{Op: "Post", URL: "https://api.example.com/bot" + token + "/sendPhoto?code=secretcode", Err: errors.New("timeout")})
	for _, format := range []string{"json", "text"} {
		var buf bytes.Buffer
		l := New(&buf, slog.LevelInfo, format)
		l.Error("request to https://api.example.com/?state=secretstate failed",
			"raw", err, Err(err), "text", "refresh "+donatty+" code=secretcode token "+token)
		for _, secret := range []string{token, donatty, "secretcode", "secretstate", "api.example.com"} {
			if strings.Contains(buf.String(), secret) {
				t.Errorf("%s: leaked %q in %s", format, secret, buf.String())
			}
		}
		if !strings.Contains(buf.String(), "timeout") {
			t.Error("the cause is lost")
		}
	}
	if got := StripURL(err).Error(); got != "timeout" {
		t.Errorf("StripURL: %q", got)
	}
}
