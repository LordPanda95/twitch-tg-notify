package storage

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"testing"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const crashPathEnv = "STORAGE_CRASH_TEST_PATH"

// TestCrashWriter is not a test: it is the process killed by TestKillDuringWrite.
func TestCrashWriter(t *testing.T) {
	path := os.Getenv(crashPathEnv)
	if path == "" {
		t.Skip("runs only as a child process")
	}
	ctx := context.Background()
	s, err := Open(ctx, Options{Path: path, BackupDir: path + "-backups", Key: bytes.Repeat([]byte{7}, 32)})
	must(t, err)
	must(t, s.SaveUser(ctx, 1, "user"))
	p, err := s.CreateProfile(ctx, 1, limits)
	must(t, err)
	fmt.Println("ready", p.ID)
	for i := 1; ; i++ {
		must(t, s.SaveStreamState(ctx, domain.StreamState{ProfileID: p.ID, PostMessageID: int64(i)}))
		must(t, s.RecordProfileError(ctx, p.ID, strconv.Itoa(i)))
		fmt.Println("saved", i) // printed only after the commit
	}
}

// Acceptance item 14: kill -9 during writes keeps the database intact and every
// confirmed write in place, and the bot keeps working with it.
func TestKillDuringWrite(t *testing.T) {
	opts := testOptions(t)
	for round := range 3 {
		opts.Path += strconv.Itoa(round)
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCrashWriter$") // #nosec G204 G702 -- the test binary itself
		cmd.Env = append(os.Environ(), crashPathEnv+"="+opts.Path)
		out, err := cmd.StdoutPipe()
		must(t, err)
		must(t, cmd.Start())
		var profileID int64
		confirmed := 0
		for sc := bufio.NewScanner(out); sc.Scan(); {
			_, _ = fmt.Sscanf(sc.Text(), "ready %d", &profileID)
			if n, _ := fmt.Sscanf(sc.Text(), "saved %d", &confirmed); n == 1 && confirmed == 50+round*37 {
				must(t, cmd.Process.Kill())
			}
		}
		_ = cmd.Wait()
		if confirmed < 50 {
			t.Fatalf("the writer stopped too early: %d", confirmed)
		}

		s, err := Open(t.Context(), opts)
		must(t, err)
		var result string
		must(t, s.write.QueryRowContext(t.Context(), "PRAGMA integrity_check").Scan(&result))
		if result != "ok" {
			t.Fatalf("integrity check: %s", result)
		}
		st, err := s.StreamState(t.Context(), profileID)
		must(t, err)
		if st.PostMessageID < int64(confirmed) {
			t.Errorf("state %d is older than confirmed %d", st.PostMessageID, confirmed)
		}
		var n int
		must(t, s.read.QueryRowContext(t.Context(), "SELECT count(*) FROM profile_errors WHERE profile_id = ?", profileID).Scan(&n))
		if n < confirmed {
			t.Errorf("%d rows, confirmed %d", n, confirmed)
		}
		must(t, s.SetEnabled(t.Context(), profileID, true))
		must(t, s.Close())
	}
}
