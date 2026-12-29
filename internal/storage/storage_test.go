package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/migrations"
)

const injection = `' OR 1=1 --`

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

type env struct {
	*Store
	clock *clock
	opts  Options
}

func testOptions(t *testing.T) Options {
	t.Helper()
	dir := t.TempDir()
	return Options{Path: filepath.Join(dir, "data dir", "bot.db"), BackupDir: filepath.Join(dir, "backups"), Key: bytes.Repeat([]byte{7}, 32)}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	c := &clock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := testOptions(t)
	opts.Now = c.now
	s, err := Open(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return &env{Store: s, clock: c, opts: opts}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got error %v, want %v", err, want)
	}
}

var limits = domain.ProfileLimits{Total: 100, PerUser: 5}

func (e *env) profile(t *testing.T, owner int64) domain.Profile {
	t.Helper()
	must(t, e.SaveUser(t.Context(), owner, "user"))
	p, err := e.CreateProfile(t.Context(), owner, limits)
	must(t, err)
	return p
}

func TestPragmas(t *testing.T) {
	e := newEnv(t)
	must(t, checkPragmas(t.Context(), e.write))
	must(t, checkPragmas(t.Context(), e.read))
	if _, err := e.read.ExecContext(t.Context(), "DELETE FROM profiles"); err == nil {
		t.Error("the reading pool must not write")
	}
}

func TestProfileSettings(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	p := e.profile(t, 1)
	if p.Enabled || !p.GoalEnabled || p.SetupStep != domain.StepTwitch || p.PostTemplate != domain.DefaultPostTemplate || !p.CreatedAt.Equal(e.clock.t) {
		t.Errorf("wrong defaults: %+v", p)
	}
	other := e.profile(t, 2)
	e.clock.advance(time.Hour)

	must(t, e.SetSetupStep(ctx, p.ID, domain.StepDone))
	must(t, e.SetTwitch(ctx, p.ID, domain.TwitchUser{ID: "10", Login: injection}))
	must(t, e.SetTelegramChannel(ctx, p.ID, -1000000000000, injection))
	must(t, e.SetEnabled(ctx, p.ID, true))
	must(t, e.SetBlocked(ctx, p.ID, true))
	must(t, e.SetDonateURL(ctx, p.ID, injection, true))
	must(t, e.SetGoalEnabled(ctx, p.ID, false))
	must(t, e.SetPostTemplate(ctx, p.ID, injection))
	must(t, e.SetCustomImage(ctx, p.ID, injection))
	changed, err := e.SetChannelOK(ctx, p.ID, false)
	must(t, err)
	if !changed {
		t.Error("channel rights must change")
	}
	if changed, _ = e.SetChannelOK(ctx, p.ID, false); changed {
		t.Error("channel rights must not change twice")
	}
	got, err := e.Profile(ctx, p.ID)
	must(t, err)
	want := domain.Profile{
		ID: p.ID, SetupStep: domain.StepDone, Enabled: true, Blocked: true, TwitchUserID: "10", TwitchLogin: injection,
		TelegramChannelID: -1000000000000, TelegramChannelTitle: injection, DonateURL: injection, DonateURLManual: true,
		PostTemplate: injection, CustomImageFileID: injection, CreatedAt: p.CreatedAt, UpdatedAt: e.clock.t,
	}
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if o, err := e.Profile(ctx, other.ID); err != nil || o != other {
		t.Errorf("another profile changed: %+v, %v", o, err)
	}
	wantErr(t, e.SetEnabled(ctx, 999, true), domain.ErrNotFound)
	_, err = e.Profile(ctx, 999)
	wantErr(t, err, domain.ErrNotFound)
}

func TestProfileLimits(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	e.profile(t, 1)
	must(t, e.SaveUser(ctx, 2, "two"))
	_, err := e.CreateProfile(ctx, 1, domain.ProfileLimits{Total: 10, PerUser: 1})
	wantErr(t, err, domain.ErrUserProfileLimit)
	_, err = e.CreateProfile(ctx, 2, domain.ProfileLimits{Total: 1, PerUser: 1})
	wantErr(t, err, domain.ErrProfileLimit)
	must(t, e.SetAppState(ctx, domain.StateRegistrationClosed, "1"))
	_, err = e.CreateProfile(ctx, 2, limits)
	wantErr(t, err, domain.ErrRegistrationClosed)
	must(t, e.SetAppState(ctx, domain.StateRegistrationClosed, ""))
	_, err = e.CreateProfile(ctx, 2, limits)
	must(t, err)
}

func TestDrafts(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	draft, linked := e.profile(t, 1), e.profile(t, 2)
	must(t, e.SetTwitch(ctx, linked.ID, domain.TwitchUser{ID: "1", Login: "my_channel"}))
	e.clock.advance(177 * 24 * time.Hour)
	since := e.clock.t.Add(-177 * 24 * time.Hour)
	ids, err := e.DraftsToWarn(ctx, since)
	must(t, err)
	if len(ids) != 1 || ids[0] != draft.ID {
		t.Fatalf("drafts to warn: %v", ids)
	}
	must(t, e.MarkDraftWarned(ctx, draft.ID))
	if ids, _ = e.DraftsToWarn(ctx, since); len(ids) != 0 {
		t.Error("a draft must be warned about once")
	}
	if ids, _ = e.ExpiredDrafts(ctx, since, e.clock.t.Add(-72*time.Hour)); len(ids) != 0 {
		t.Error("a draft must live 3 days after the warning")
	}
	e.clock.advance(72 * time.Hour)
	warned := e.clock.t.Add(-72 * time.Hour)
	since = e.clock.t.Add(-180 * 24 * time.Hour)
	if ids, _ = e.ExpiredDrafts(ctx, since, warned); len(ids) != 1 {
		t.Fatalf("expired drafts: %v", ids)
	}
	// Any change cancels the deletion.
	must(t, e.SetGoalEnabled(ctx, draft.ID, false))
	if ok, err := e.DeleteExpiredDraft(ctx, draft.ID, since, warned); ok || err != nil {
		t.Errorf("a touched draft was deleted: %v %v", ok, err)
	}
	if ok, err := e.DeleteExpiredDraft(ctx, linked.ID, e.clock.t, e.clock.t); ok || err != nil {
		t.Errorf("a linked profile was deleted: %v %v", ok, err)
	}
}

func TestMembers(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	p, other := e.profile(t, 1), e.profile(t, 2)
	must(t, e.SaveUser(ctx, 3, injection))
	expires := e.clock.t.Add(24 * time.Hour)
	must(t, e.CreateInvite(ctx, p.ID, "hash", expires))

	_, err := e.AcceptInvite(ctx, injection, 3)
	wantErr(t, err, domain.ErrNotFound)
	_, err = e.AcceptInvite(ctx, "hash", 1)
	wantErr(t, err, domain.ErrAlreadyMember)
	id, err := e.AcceptInvite(ctx, "hash", 3)
	must(t, err)
	if id != p.ID {
		t.Errorf("wrong profile %d", id)
	}
	_, err = e.AcceptInvite(ctx, "hash", 2)
	wantErr(t, err, domain.ErrNotFound)

	must(t, e.CreateInvite(ctx, p.ID, "old", expires))
	e.clock.advance(24 * time.Hour)
	_, err = e.AcceptInvite(ctx, "old", 2)
	wantErr(t, err, domain.ErrExpired)

	_, err = e.Role(ctx, other.ID, 3)
	wantErr(t, err, domain.ErrNotFound)
	wantErr(t, e.RemoveAdmin(ctx, p.ID, 1), domain.ErrNotFound)
	wantErr(t, e.TransferOwnership(ctx, p.ID, 1, 2, 5), domain.ErrNotFound)
	wantErr(t, e.TransferOwnership(ctx, p.ID, 3, 1, 5), domain.ErrNotFound)
	must(t, e.CreateInvite(ctx, p.ID, "pending", e.clock.t.Add(time.Hour)))
	must(t, e.TransferOwnership(ctx, p.ID, 1, 3, 5))
	_, err = e.AcceptInvite(ctx, "pending", 2)
	wantErr(t, err, domain.ErrNotFound)
	members, err := e.Members(ctx, p.ID)
	must(t, err)
	if len(members) != 2 || members[0].TelegramID != 3 || members[0].Role != domain.RoleOwner || members[1].Role != domain.RoleAdmin {
		t.Errorf("wrong members: %+v", members)
	}
	must(t, e.SetReachable(ctx, 2, false))
	owners, err := e.ReachableOwners(ctx)
	must(t, err)
	if len(owners) != 1 || owners[0] != 3 {
		t.Errorf("wrong owners: %v", owners)
	}
	must(t, e.RemoveAdmin(ctx, p.ID, 1))
	list, err := e.UserProfiles(ctx, 1)
	must(t, err)
	if len(list) != 0 {
		t.Error("a removed administrator still sees the profile")
	}
	// A recipient at the limit cannot take one more profile.
	must(t, e.CreateInvite(ctx, p.ID, "again", e.clock.t.Add(time.Hour)))
	_, err = e.AcceptInvite(ctx, "again", 2)
	must(t, err)
	wantErr(t, e.TransferOwnership(ctx, p.ID, 3, 2, 1), domain.ErrUserProfileLimit)
}

func TestLogins(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	p := e.profile(t, 1)
	create := func(link string) {
		must(t, e.CreateLogin(ctx, link, domain.Login{Provider: domain.ProviderDonatty, ProfileID: p.ID, TelegramID: 1, ExpiresAt: e.clock.t.Add(30 * time.Minute)}))
	}
	start := domain.LoginStart{StateHash: "state", BrowserHash: "browser", CodeVerifier: "verifier-value"}

	create("link")
	_, err := e.LoginByLink(ctx, injection)
	wantErr(t, err, domain.ErrNotFound)
	_, err = e.FinishLogin(ctx, "state", "browser")
	wantErr(t, err, domain.ErrNotFound)
	_, err = e.StartLogin(ctx, "link", domain.LoginStart{StateHash: "first", BrowserHash: "browser", CodeVerifier: "v"})
	must(t, err)
	_, err = e.StartLogin(ctx, "link", start)
	must(t, err)
	_, err = e.FinishLogin(ctx, "first", "browser")
	wantErr(t, err, domain.ErrNotFound)
	assertNotInFiles(t, e, "verifier-value")
	l, err := e.FinishLogin(ctx, "state", "browser")
	must(t, err)
	if l.CodeVerifier != "verifier-value" || l.ProfileID != p.ID || l.TelegramID != 1 {
		t.Errorf("wrong login: %+v", l)
	}
	_, err = e.FinishLogin(ctx, "state", "browser")
	wantErr(t, err, domain.ErrNotFound)

	for _, browser := range []string{"", "other"} {
		create("link" + browser)
		_, err = e.StartLogin(ctx, "link"+browser, start)
		must(t, err)
		_, err = e.FinishLogin(ctx, "state", browser)
		wantErr(t, err, domain.ErrBrowserMismatch)
		_, err = e.FinishLogin(ctx, "state", "browser")
		wantErr(t, err, domain.ErrNotFound)
	}

	create("late")
	_, err = e.StartLogin(ctx, "late", start)
	must(t, err)
	e.clock.advance(30 * time.Minute)
	_, err = e.LoginByLink(ctx, "late")
	wantErr(t, err, domain.ErrExpired)
	_, err = e.FinishLogin(ctx, "state", "browser")
	wantErr(t, err, domain.ErrExpired)
}

func donattyConn(profileID int64, now time.Time) domain.DonattyConnection {
	return domain.DonattyConnection{
		ProfileID: profileID, Status: domain.DonattyActive,
		Account: domain.DonattyAccount{StreamerID: fmt.Sprint("str-", profileID), DisplayName: injection, DonatePageURL: "https://example.com/donate"},
		Tokens:  domain.DonattyTokens{Access: "access-value", Refresh: "refresh-value", AccessExpiresAt: now.Add(time.Hour), RefreshedAt: now},
	}
}

func TestDonattyConnections(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	p, other := e.profile(t, 1), e.profile(t, 2)
	conn := donattyConn(p.ID, e.clock.t)
	must(t, e.SaveDonattyConnection(ctx, conn, 1))
	must(t, e.SaveDonattyConnection(ctx, conn, 1)) // reconnecting does not need a new slot
	got, err := e.DonattyConnection(ctx, p.ID)
	must(t, err)
	if got != conn {
		t.Errorf("got %+v", got)
	}
	assertNotInFiles(t, e, "access-value", "refresh-value")
	wantErr(t, e.SaveDonattyConnection(ctx, donattyConn(other.ID, e.clock.t), 1), domain.ErrDonattyLimit)
	if free, _ := e.DonattySlotFree(ctx, other.ID, 0); !free {
		t.Error("zero means no limit")
	}

	_, err = e.BeginDonattyRefresh(ctx, p.ID)
	must(t, err)
	_, err = e.BeginDonattyRefresh(ctx, p.ID)
	wantErr(t, err, domain.ErrRefreshInProgress)
	ids, err := e.InterruptedDonattyRefreshes(ctx)
	must(t, err)
	if len(ids) != 1 || ids[0] != p.ID {
		t.Errorf("interrupted: %v", ids)
	}
	must(t, e.CancelDonattyRefresh(ctx, p.ID))
	_, err = e.BeginDonattyRefresh(ctx, p.ID)
	must(t, err)
	next := domain.DonattyTokens{Access: "a2", Refresh: "r2", AccessExpiresAt: e.clock.t.Add(2 * time.Hour), RefreshedAt: e.clock.t.Add(time.Hour)}
	must(t, e.CompleteDonattyRefresh(ctx, p.ID, next))
	wantErr(t, e.CompleteDonattyRefresh(ctx, p.ID, next), domain.ErrNotFound)
	if got, _ = e.DonattyConnection(ctx, p.ID); got.Tokens != next || got.Status != domain.DonattyActive {
		t.Errorf("got %+v", got)
	}
	if ids, _ = e.StaleDonattyConnections(ctx, e.clock.t); len(ids) != 0 {
		t.Errorf("stale: %v", ids)
	}
	if ids, _ = e.StaleDonattyConnections(ctx, next.RefreshedAt); len(ids) != 1 {
		t.Errorf("stale: %v", ids)
	}
	if changed, _ := e.RequireDonattyReconnect(ctx, p.ID); !changed {
		t.Error("status must change")
	}
	if changed, _ := e.RequireDonattyReconnect(ctx, p.ID); changed {
		t.Error("status must change once")
	}
	_, err = e.BeginDonattyRefresh(ctx, p.ID)
	wantErr(t, err, domain.ErrReconnectRequired)
	must(t, e.SaveDonattyConnection(ctx, donattyConn(other.ID, e.clock.t), 1))
}

func TestTokensAreBoundToProfileAndKey(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	p, other := e.profile(t, 1), e.profile(t, 2)
	must(t, e.SaveDonattyConnection(ctx, donattyConn(p.ID, e.clock.t), 0))
	must(t, e.SaveDonattyConnection(ctx, donattyConn(other.ID, e.clock.t), 0))
	_, err := e.write.ExecContext(ctx, `UPDATE donatty_connections SET access_token_enc =
		(SELECT access_token_enc FROM donatty_connections WHERE profile_id = ?) WHERE profile_id = ?`, p.ID, other.ID)
	must(t, err)
	if c, err := e.DonattyConnection(ctx, other.ID); err != nil || c.Status != domain.DonattyReconnectRequired || c.Tokens.Access != "" {
		t.Errorf("a moved token was accepted: %v", err)
	}
	must(t, e.Close())
	e.opts.Key = bytes.Repeat([]byte{8}, 32)
	s, err := Open(ctx, e.opts)
	must(t, err)
	defer func() { _ = s.Close() }()
	if c, err := s.DonattyConnection(ctx, p.ID); err != nil || c.Status != domain.DonattyReconnectRequired {
		t.Errorf("wrong status after the key was replaced: %v %v", c.Status, err)
	}
}

func assertNotInFiles(t *testing.T, e *env, secrets ...string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(e.opts.Path + suffix)
		must(t, err)
		for _, s := range secrets {
			if bytes.Contains(data, []byte(s)) {
				t.Errorf("%q is stored in plain text", s)
			}
		}
	}
}

func TestStreamState(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	p, other := e.profile(t, 1), e.profile(t, 2)
	st, err := e.StreamState(ctx, p.ID)
	must(t, err)
	if st != (domain.StreamState{ProfileID: p.ID}) {
		t.Errorf("wrong zero state: %+v", st)
	}
	want := domain.StreamState{
		ProfileID: p.ID, IsLive: true, StreamID: "s", Title: injection, Game: injection, StartedAt: e.clock.t, GoalText: "g",
		GoalFailures: 2, ImageHash: "h", PostChannelID: -1000000000000, PostMessageID: 5, SendStartedAt: e.clock.t,
		SendAttempts: 1, PostRemoved: true, RemovePending: true, OfflineCount: 3, LastPostUpdateAt: e.clock.t.Add(time.Millisecond),
	}
	must(t, e.SaveStreamState(ctx, want))
	if st, err = e.StreamState(ctx, p.ID); err != nil || st != want {
		t.Errorf("got %+v, %v", st, err)
	}
	if st, _ = e.StreamState(ctx, other.ID); st.IsLive {
		t.Error("the state leaked to another profile")
	}
	watched, err := e.WatchedProfiles(ctx)
	must(t, err)
	if len(watched) != 1 || watched[0].State != want {
		t.Errorf("a disabled profile with a post must be watched: %+v", watched)
	}
	must(t, e.SetTwitch(ctx, other.ID, domain.TwitchUser{ID: "7", Login: "my_channel"}))
	must(t, e.SetTelegramChannel(ctx, other.ID, -1000000000000, "title"))
	must(t, e.SetEnabled(ctx, other.ID, true))
	if watched, _ = e.WatchedProfiles(ctx); len(watched) != 2 {
		t.Errorf("watched: %+v", watched)
	}
	must(t, e.SetBlocked(ctx, other.ID, true))
	if watched, _ = e.WatchedProfiles(ctx); len(watched) != 1 {
		t.Errorf("a blocked profile is watched: %+v", watched)
	}
	if ids, _ := e.ProfilesByChannel(ctx, -1000000000000); len(ids) != 1 || ids[0] != other.ID {
		t.Errorf("by channel: %v", ids)
	}
}

func TestOperator(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	p, other := e.profile(t, 1), e.profile(t, 2)
	must(t, e.SetTwitch(ctx, p.ID, domain.TwitchUser{ID: "1", Login: "my_channel"}))
	must(t, e.SetEnabled(ctx, p.ID, true))
	must(t, e.SaveStreamState(ctx, domain.StreamState{ProfileID: p.ID, IsLive: true}))
	must(t, e.SetBlocked(ctx, other.ID, true))
	must(t, e.RecordProfileError(ctx, p.ID, "post_failed"))
	st, err := e.Stats(ctx, e.clock.t)
	must(t, err)
	if st != (domain.Stats{Profiles: 2, Enabled: 1, Blocked: 1, Live: 1, Errors: 1}) {
		t.Errorf("stats: %+v", st)
	}
	for _, tc := range []struct {
		q    domain.ProfileQuery
		want int
	}{
		{domain.ProfileQuery{}, 2},
		{domain.ProfileQuery{Filter: domain.FilterLive}, 1},
		{domain.ProfileQuery{Filter: domain.FilterBlocked}, 1},
		{domain.ProfileQuery{Filter: domain.FilterErrors, ErrorsSince: e.clock.t}, 1},
		{domain.ProfileQuery{Filter: domain.FilterErrors, ErrorsSince: e.clock.t.Add(time.Second)}, 0},
		{domain.ProfileQuery{Search: "MY_ch"}, 1},
		{domain.ProfileQuery{Search: "%"}, 0},
		{domain.ProfileQuery{Search: injection}, 0},
		{domain.ProfileQuery{Filter: injection}, 0},
	} {
		tc.q.Limit = 10
		page, total, err := e.FindProfiles(ctx, tc.q)
		if err != nil || total != tc.want || len(page) != tc.want {
			t.Errorf("%+v: got %d of %d, %v", tc.q, len(page), total, err)
		}
	}
	page, total, _ := e.FindProfiles(ctx, domain.ProfileQuery{Limit: 1, Offset: 1})
	if total != 2 || len(page) != 1 || page[0].Profile.ID != other.ID {
		t.Error("wrong page")
	}
	_, err = e.LastProfileError(ctx, other.ID)
	wantErr(t, err, domain.ErrNotFound)
	last, err := e.LastProfileError(ctx, p.ID)
	if err != nil || last.Event != "post_failed" {
		t.Errorf("last error: %+v %v", last, err)
	}
	must(t, e.DeleteOldErrors(ctx, e.clock.t.Add(time.Second)))
	if list, _ := e.RecentErrors(ctx, time.Time{}, 10); len(list) != 0 {
		t.Error("old errors were kept")
	}
	must(t, e.LogOperatorAction(ctx, domain.OperatorAction{Action: "close_registration"}))
}

func TestDeleteProfileErasesEverything(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	p, other := e.profile(t, 1), e.profile(t, 2)
	for _, id := range []int64{p.ID, other.ID} {
		must(t, e.SaveDonattyConnection(ctx, donattyConn(id, e.clock.t), 0))
		must(t, e.CreateInvite(ctx, id, domain.HashCode(fmt.Sprint(id)), e.clock.t.Add(time.Hour)))
		must(t, e.CreateLogin(ctx, fmt.Sprint(id), domain.Login{Provider: domain.ProviderTwitch, ProfileID: id, TelegramID: 1, ExpiresAt: e.clock.t.Add(time.Hour)}))
		must(t, e.SaveStreamState(ctx, domain.StreamState{ProfileID: id}))
		must(t, e.RecordProfileError(ctx, id, "event"))
		must(t, e.LogOperatorAction(ctx, domain.OperatorAction{Action: "block", ProfileID: id}))
	}
	must(t, e.DeleteProfile(ctx, p.ID))
	for table, column := range map[string]string{
		"profiles": "id", "profile_admins": "profile_id", "invites": "profile_id", "donatty_connections": "profile_id",
		"oauth_states": "profile_id", "stream_state": "profile_id", "profile_errors": "profile_id", "operator_log": "profile_id",
	} {
		for id, want := range map[int64]int{p.ID: 0, other.ID: 1} {
			var n int
			must(t, e.read.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE "+column+" = ?", id).Scan(&n))
			if n != want {
				t.Errorf("%s: %d rows of profile %d, want %d", table, n, id, want)
			}
		}
	}
	_, err := e.User(ctx, 1)
	wantErr(t, err, domain.ErrNotFound)
	if _, err := e.User(ctx, 2); err != nil {
		t.Errorf("a user with a profile was erased: %v", err)
	}
	wantErr(t, e.DeleteProfile(ctx, p.ID), domain.ErrNotFound)
}

func TestBackupRotation(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	p := e.profile(t, 1)
	for range keepBackups + 2 {
		e.clock.advance(24 * time.Hour)
		must(t, e.Backup(ctx))
	}
	files, err := filepath.Glob(filepath.Join(e.opts.BackupDir, "*"))
	must(t, err)
	if len(files) != keepBackups {
		t.Fatalf("copies: %v", files)
	}
	info, err := os.Stat(files[0])
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	if v, _ := e.AppState(ctx, domain.StateLastBackupAt); v == "" {
		t.Error("the time of the copy is not saved")
	}
	opts := e.opts
	opts.Path = files[len(files)-1]
	s, err := Open(ctx, opts)
	must(t, err)
	defer func() { _ = s.Close() }()
	if got, err := s.Profile(ctx, p.ID); err != nil || got != p {
		t.Errorf("the copy is not usable: %v", err)
	}
}

// Acceptance item 19: an update keeps the data and makes a copy first.
func TestUpgradeKeepsData(t *testing.T) {
	e, ctx := newEnv(t), t.Context()
	p := e.profile(t, 1)
	must(t, e.Close())
	if _, err := os.Stat(e.opts.BackupDir); !errors.Is(err, os.ErrNotExist) {
		t.Error("a new database needs no copy")
	}
	init, err := fs.ReadFile(migrations.FS, "00001_init.sql")
	must(t, err)
	next := fstest.MapFS{
		"00001_init.sql": {Data: init},
		"00002_next.sql": {Data: []byte("-- +goose Up\nALTER TABLE profiles ADD COLUMN extra TEXT NOT NULL DEFAULT 'x';\n")},
	}
	s, err := open(ctx, e.opts, next)
	must(t, err)
	if got, err := s.Profile(ctx, p.ID); err != nil || got != p {
		t.Errorf("data lost: %+v %v", got, err)
	}
	must(t, s.Close())
	if copies, _ := filepath.Glob(filepath.Join(e.opts.BackupDir, prefixMigration+"*")); len(copies) != 1 {
		t.Errorf("copies: %v", copies)
	}
}

func TestOpenRejectsBadKey(t *testing.T) {
	opts := testOptions(t)
	opts.Key = []byte("short")
	if _, err := Open(context.Background(), opts); err == nil || strings.Contains(err.Error(), "short") {
		t.Errorf("got %v", err)
	}
}
