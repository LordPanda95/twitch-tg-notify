package monitor

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/storage"
)

const (
	channel  = int64(-1000000000000)
	channel2 = int64(-1000000000001)
)

var errBroken = errors.New("broken")

// world fakes every service around the monitor, the database is real.
type world struct {
	*Monitor
	t     *testing.T
	store *storage.Store
	opts  Options

	mu      sync.Mutex
	now     time.Time
	streams map[string]domain.Stream
	twitch  error
	asked   [][]string
	preview []byte
	// onPreview runs before the picture is returned.
	onPreview func()
	goal      string
	goalErr   error
	// Errors of the next calls, one by one.
	sendErrs, editErrs, removeErrs, notifyErrs []error
	onSend                                     func()
	log                                        []string // calls of the publisher
	posts                                      []domain.PostData
	images                                     []domain.Image
	nextID                                     int64
	notices                                    []domain.Notice
	rights                                     domain.ChatMember
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, now: time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC), streams: map[string]domain.Stream{}, preview: []byte("one")}
	dir := t.TempDir()
	var err error
	w.store, err = storage.Open(t.Context(), storage.Options{
		Path: filepath.Join(dir, "bot.db"), BackupDir: filepath.Join(dir, "b"), Key: bytes.Repeat([]byte{1}, 32), Now: w.clock,
	})
	w.must(err)
	t.Cleanup(func() { _ = w.store.Close() })
	w.opts = Options{
		Streams: w, Goals: w, Publisher: w, Rights: w, Store: w.store, Profiles: w.store, Errors: w.store, Notifier: w,
		FormatGoal: func(g domain.Goal) string { return g.Raised }, PollInterval: time.Minute, UpdateInterval: 5 * time.Minute,
		OfflineConfirmations: 3, Now: w.clock,
	}
	w.Monitor = New(w.opts)
	return w
}

// restart forgets everything that is not in the database.
func (w *world) restart() { w.Monitor = New(w.opts) }

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) clock() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.now }

// tick moves the time by one poll interval and polls.
func (w *world) tick(n int) {
	w.t.Helper()
	for range n {
		w.mu.Lock()
		w.now = w.now.Add(time.Minute)
		w.mu.Unlock()
		w.poll(w.t.Context())
		w.wg.Wait()
	}
}

func (w *world) profile(twitchID string, chat int64) int64 {
	w.t.Helper()
	ctx := w.t.Context()
	w.must(w.store.SaveUser(ctx, 1, "user"))
	p, err := w.store.CreateProfile(ctx, 1, domain.ProfileLimits{Total: 100, PerUser: 100})
	w.must(err)
	w.must(w.store.SetTwitch(ctx, p.ID, domain.TwitchUser{ID: twitchID, Login: "my_channel"}))
	w.must(w.store.SetTelegramChannel(ctx, p.ID, chat, "title"))
	w.must(w.store.SetDonateURL(ctx, p.ID, "https://example.com/donate", true))
	w.must(w.store.SetEnabled(ctx, p.ID, true))
	return p.ID
}

func (w *world) goLive(id string) {
	w.streams[id] = domain.Stream{ID: "s1", UserID: id, UserLogin: "my_channel", UserName: "My", Title: "title", Game: "game", ThumbnailURL: "u"}
}

func (w *world) state(id int64) domain.StreamState {
	w.t.Helper()
	st, err := w.store.StreamState(w.t.Context(), id)
	w.must(err)
	return st
}

func (w *world) want(what, calls string, notices ...domain.Notice) {
	w.t.Helper()
	if got := strings.Join(w.log, " "); got != calls {
		w.t.Fatalf("%s: calls %q, want %q", what, got, calls)
	}
	if !slices.Equal(w.notices, notices) {
		w.t.Fatalf("%s: notices %v, want %v", what, w.notices, notices)
	}
	w.log, w.notices = nil, nil
}

func pop(errs *[]error) error {
	if len(*errs) == 0 {
		return nil
	}
	err := (*errs)[0]
	*errs = (*errs)[1:]
	return err
}

func (w *world) Streams(_ context.Context, ids []string) (map[string]domain.Stream, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked = append(w.asked, ids)
	if w.twitch != nil {
		return nil, w.twitch
	}
	out := map[string]domain.Stream{}
	for _, id := range ids {
		if s, ok := w.streams[id]; ok {
			out[id] = s
		}
	}
	return out, nil
}

func (w *world) Preview(context.Context, string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.onPreview != nil {
		w.onPreview()
	}
	if w.preview == nil {
		return nil, domain.ErrPreviewNotReady
	}
	return w.preview, nil
}

func (w *world) ActiveGoal(context.Context, int64) (domain.Goal, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.goalErr != nil {
		return domain.Goal{}, w.goalErr
	}
	if w.goal == "" {
		return domain.Goal{}, domain.ErrNoGoal
	}
	return domain.Goal{Raised: w.goal}, nil
}

func (w *world) Notify(_ context.Context, _ int64, n domain.Notice) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := pop(&w.notifyErrs); err != nil {
		return err
	}
	w.notices = append(w.notices, n)
	return nil
}

func (w *world) BotMember(context.Context, int64) (domain.ChatMember, error) { return w.rights, nil }
func (w *world) ValidateTemplate(string) error                               { return nil }

func (w *world) Render(d domain.PostData) (domain.Post, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.posts = append(w.posts, d)
	return domain.Post{CaptionHTML: d.Title + d.Game + d.Template + d.DonateText}, nil
}

func (w *world) call(name string, errs *[]error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, name)
	return pop(errs)
}

func (w *world) Send(_ context.Context, chat int64, _ domain.Post, image domain.Image) (domain.PostRef, error) {
	if w.onSend != nil {
		w.onSend()
	}
	if err := w.call("send", &w.sendErrs); err != nil {
		return domain.PostRef{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.images = append(w.images, image)
	w.nextID++
	return domain.PostRef{ChannelID: chat, MessageID: w.nextID}, nil
}

func (w *world) EditMedia(_ context.Context, _ domain.PostRef, _ domain.Post, image domain.Image) error {
	w.mu.Lock()
	w.images = append(w.images, image)
	w.mu.Unlock()
	return w.call("media", &w.editErrs)
}

func (w *world) EditCaption(context.Context, domain.PostRef, domain.Post) error {
	return w.call("caption", &w.editErrs)
}

func (w *world) Remove(context.Context, domain.PostRef) (domain.RemoveResult, error) {
	return domain.PostDeleted, w.call("remove", &w.removeErrs)
}

func TestStreamLifecycle(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	w.tick(1)
	w.want("offline", "")
	w.goLive("10")
	w.tick(1)
	w.want("start", "send")
	if st := w.state(id); st.PostMessageID != 1 || !st.IsLive || !st.SendStartedAt.IsZero() {
		t.Errorf("state %+v", st)
	}
	w.tick(10)
	w.want("nothing changed (FR-36)", "")

	w.preview = []byte("two")
	w.tick(5)
	w.want("new screenshot", "media")
	s := w.streams["10"]
	s.Title, s.UserLogin = "<b>new & hot", "renamed"
	w.streams["10"] = s
	w.tick(5)
	w.want("new title", "caption")
	if p, _ := w.store.Profile(t.Context(), id); p.TwitchLogin != "renamed" {
		t.Errorf("login %q", p.TwitchLogin)
	}
	if d := w.posts[len(w.posts)-1]; d.Title != "<b>new & hot" || d.ChannelLogin != "renamed" || d.ChannelName != "My" {
		t.Errorf("post data %+v", d)
	}

	delete(w.streams, "10")
	w.tick(2)
	w.want("not confirmed yet", "")
	w.tick(1)
	w.want("end", "remove")
	if st := w.state(id); st != (domain.StreamState{ProfileID: id}) {
		t.Errorf("state %+v", st)
	}
	w.goLive("10")
	w.tick(1)
	w.want("next stream", "send")
}

func TestInterruptedStreamKeepsPost(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	w.goLive("10")
	w.tick(1)
	s := w.streams["10"]
	for range 3 { // interruptions do not add up (FR-24)
		delete(w.streams, "10")
		w.tick(2)
		s.ID += "x"
		w.streams["10"] = s
		w.tick(1)
	}
	w.want("interruptions", "send")
	if st := w.state(id); st.StreamID != "s1xxx" || st.OfflineCount != 0 {
		t.Errorf("state %+v", st)
	}
	// Errors of Twitch neither end the stream nor count (FR-25).
	delete(w.streams, "10")
	w.tick(2)
	w.twitch = errBroken
	w.tick(20)
	w.want("twitch is down", "")
	w.twitch = nil
	w.tick(1)
	w.want("confirmed", "remove")
}

func TestChannelsAreAskedOnce(t *testing.T) {
	w := newWorld(t)
	w.profile("10", channel)
	w.profile("10", channel2)
	w.profile("20", channel)
	off := w.profile("30", channel)
	w.must(w.store.SetEnabled(t.Context(), off, false))
	w.tick(1)
	if len(w.asked) != 1 || !slices.Equal(w.asked[0], []string{"10", "20"}) {
		t.Errorf("asked %v", w.asked)
	}
}

func TestOneFailureDoesNotAffectOthers(t *testing.T) {
	w := newWorld(t)
	w.Monitor = New(func() Options { o := w.opts; o.Workers = 1; return o }())
	first, second := w.profile("10", channel), w.profile("20", channel2)
	w.goLive("10")
	w.goLive("20")
	w.sendErrs = []error{domain.ErrTemporary}
	w.tick(1)
	w.want("two sends", "send send")
	if w.state(first).HasPost() == w.state(second).HasPost() {
		t.Error("exactly one post must be published")
	}
	w.tick(1) // FR-30
	w.want("retry", "send")
	if e, err := w.store.Stats(t.Context(), time.Time{}); err != nil || e.Errors != 1 {
		t.Errorf("errors %+v %v", e, err)
	}
}

func TestLostSend(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	w.goLive("10")
	w.sendErrs = []error{domain.ErrOutcomeUnknown}
	w.tick(1)
	w.want("lost once", "send")
	w.tick(1)
	w.want("repeated", "send", domain.NoticePossibleDuplicate)
	w.tick(3)
	w.want("published", "")

	w.must(w.TakeDown(t.Context(), id))
	delete(w.streams, "10")
	w.tick(3)
	w.want("removed", "remove")
	w.goLive("10")
	w.sendErrs = []error{domain.ErrOutcomeUnknown, domain.ErrOutcomeUnknown, domain.ErrOutcomeUnknown}
	w.tick(5)
	w.want("stopped", "send send", domain.NoticePublishStopped)
	w.restart()
	w.tick(2)
	w.want("still stopped after a restart", "")
	w.must(w.PublishAgain(t.Context(), id))
	if err := w.PublishAgain(t.Context(), id); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("second press: %v", err)
	}
	w.tick(2)
	w.want("one more attempt", "send", domain.NoticePublishStopped)
	delete(w.streams, "10")
	w.tick(3)
	w.want("ended", "", domain.NoticeOutcomeUnknown)
	if st := w.state(id); st.SendAttempts != 0 || st.IsLive {
		t.Errorf("state %+v", st)
	}
	if err := w.PublishAgain(t.Context(), id); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("after the stream: %v", err)
	}
}

// The table of FR-44. A crash leaves only the database.
func TestRestart(t *testing.T) {
	sending := func(w *world, st *domain.StreamState) { st.SendStartedAt = w.now }
	posted := func(w *world, st *domain.StreamState) {
		st.PostChannelID, st.PostMessageID, st.LastPostUpdateAt = channel, 7, w.now
		st.ImageHash = hash("preview", w.preview)
	}
	for name, tc := range map[string]struct {
		before  func(*world, *domain.StreamState)
		live    bool
		calls   string
		notices []domain.Notice
	}{
		"no post, live":     {live: true, calls: "send"},
		"no post, offline":  {},
		"post, live":        {before: posted, live: true, calls: "caption"}, // checked although nothing changed
		"post, offline":     {before: posted, calls: "remove"},
		"unknown, live":     {before: sending, live: true, calls: "send", notices: []domain.Notice{domain.NoticePossibleDuplicate}},
		"unknown, offline":  {before: sending, notices: []domain.Notice{domain.NoticeOutcomeUnknown}},
		"removed, live":     {before: func(_ *world, st *domain.StreamState) { st.PostRemoved = true }, live: true},
		"unknown twice, on": {before: func(w *world, st *domain.StreamState) { sending(w, st); st.SendAttempts = 1 }, live: true, notices: []domain.Notice{domain.NoticePublishStopped}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			id := w.profile("10", channel)
			st := domain.StreamState{ProfileID: id, IsLive: true, StreamID: "s1", Title: "title", Game: "game"}
			if tc.before != nil {
				tc.before(w, &st)
			}
			w.must(w.store.SaveStreamState(t.Context(), st))
			if tc.live {
				w.goLive("10")
			}
			w.tick(6)
			w.want("after a restart", tc.calls, tc.notices...)
		})
	}
}

func TestOverduePostIsUpdatedAtOnce(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	w.goLive("10")
	w.tick(1)
	w.want("start", "send")
	w.now = w.now.Add(5 * time.Minute)
	w.restart()
	w.poll(t.Context())
	w.wg.Wait()
	w.want("overdue", "caption")

	// The post was deleted while the bot was off: no duplicate (FR-42, FR-45).
	w.restart()
	w.editErrs = []error{domain.ErrPostNotFound}
	w.tick(20)
	w.want("deleted by hand", "caption")
	if st := w.state(id); !st.PostRemoved || st.HasPost() {
		t.Errorf("state %+v", st)
	}
	w.streams["10"] = domain.Stream{ID: "other", UserID: "10", UserLogin: "my_channel"}
	w.tick(1)
	w.want("the same stream resumed", "")
	delete(w.streams, "10")
	w.tick(3)
	w.goLive("10")
	w.tick(1)
	w.want("next stream", "send")
}

func TestStopDuringSendKeepsPost(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	w.goLive("10")
	ctx, cancel := context.WithCancel(t.Context())
	w.onSend = func() {
		cancel()
		if st := w.state(id); st.SendStartedAt.IsZero() {
			t.Error("the mark must be saved before sending (FR-46)")
		}
	}
	w.poll(ctx)
	w.wg.Wait()
	if st := w.state(id); st.PostMessageID != 1 {
		t.Errorf("the post was lost: %+v", st)
	}
}

type brokenStore struct {
	domain.StreamStore
	fail func(domain.StreamState) bool
}

func (b *brokenStore) SaveStreamState(ctx context.Context, st domain.StreamState) error {
	if b.fail(st) {
		return errBroken
	}
	return b.StreamStore.SaveStreamState(ctx, st)
}

func TestDatabaseFailure(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	broken := true
	w.opts.Store = &brokenStore{StreamStore: w.store, fail: func(st domain.StreamState) bool { return broken && st.HasPost() }}
	w.restart()
	w.goLive("10")
	w.tick(3)
	w.want("the post is remembered", "send")
	broken = false
	w.tick(1)
	if st := w.state(id); st.PostMessageID != 1 {
		t.Errorf("state %+v", st)
	}

	w = newWorld(t)
	w.profile("10", channel)
	w.opts.Store = &brokenStore{StreamStore: w.store, fail: func(st domain.StreamState) bool { return !st.SendStartedAt.IsZero() }}
	w.restart()
	w.goLive("10")
	w.tick(3)
	w.want("nothing is sent without a mark", "")
}

func TestGoalProgress(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	last := func() string { return w.posts[len(w.posts)-1].DonateText }
	w.goLive("10")
	w.goal = "100"
	w.tick(1)
	if last() != "100" {
		t.Errorf("text %q", last())
	}
	w.goalErr = domain.ErrTemporary
	for i, want := range []string{"100", "100", "", ""} { // FR-39
		w.tick(5)
		if last() != want {
			t.Errorf("failure %d: %q, want %q", i+1, last(), want)
		}
	}
	w.goalErr = nil
	w.goal = "200"
	w.tick(5)
	if last() != "200" || w.state(id).GoalFailures != 0 {
		t.Errorf("text %q", last())
	}
	for _, err := range []error{domain.ErrReconnectRequired, domain.ErrNotFound, domain.ErrNoGoal} {
		w.goalErr = err
		w.tick(5)
		if last() != "" {
			t.Errorf("%v: %q", err, last())
		}
	}
	w.goalErr = nil
	w.must(w.store.SetGoalEnabled(t.Context(), id, false))
	w.must(w.Refresh(t.Context(), id))
	if last() != "" {
		t.Errorf("disabled: %q", last())
	}
}

// FR-29: a screenshot, then the picture of the administrator, then the placeholder.
func TestImages(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	last := func() domain.Image { return w.images[len(w.images)-1] }
	w.preview = nil
	w.goLive("10")
	w.tick(1)
	if i := last(); i.FileID != "" || i.JPEG != nil {
		t.Errorf("want the placeholder, got %+v", i)
	}
	w.must(w.store.SetCustomImage(t.Context(), id, "file"))
	w.must(w.Refresh(t.Context(), id))
	w.want("own picture instead of the placeholder", "send media")
	if last().FileID != "file" {
		t.Error("want own picture")
	}
	w.preview = []byte("one")
	w.tick(5)
	w.want("screenshot is ready", "media")
	if i := last(); string(i.JPEG) != "one" || i.FileID != "" {
		t.Error("want the screenshot")
	}
	w.preview = nil
	w.tick(5)
	w.want("the old screenshot stays", "")
	w.must(w.store.SetCustomImage(t.Context(), id, ""))
	w.must(w.Refresh(t.Context(), id))
	w.want("own picture is not used", "")
}

// Twitch caches a screenshot for five minutes, and some of its servers for
// longer. The bot itself fills the cache.
func TestScreenshotFromCache(t *testing.T) {
	for cache, want := range map[time.Duration]int{5 * time.Minute: 10, 6 * time.Minute: 8, 8 * time.Minute: 6} {
		w := newWorld(t)
		w.profile("10", channel)
		var filled time.Time
		requests := 0
		w.onPreview = func() {
			requests++
			if w.now.Sub(filled) > cache {
				filled = w.now
				w.preview = []byte(w.now.String())
			}
		}
		w.goLive("10")
		w.tick(1)
		w.log = nil
		w.tick(60)
		if n := len(w.log); n < want || n > 12 {
			t.Errorf("%v: %d updates in an hour, want %d", cache, n, want)
		}
		if requests > 30 {
			t.Errorf("%v: %d requests in an hour", cache, requests)
		}
	}
}

func TestOwnPictureAtStart(t *testing.T) {
	for name, preview := range map[string][]byte{"no screenshot": nil, "screenshot": []byte("one")} {
		w := newWorld(t)
		w.must(w.store.SetCustomImage(t.Context(), w.profile("10", channel), "file"))
		w.preview = preview
		w.goLive("10")
		w.tick(1)
		if i := w.images[0]; string(i.JPEG) != string(preview) || (i.FileID == "file") != (preview == nil) {
			t.Errorf("%s: %+v", name, i)
		}
	}
}

func TestRights(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	w.goLive("10")
	w.sendErrs = []error{domain.ErrNoRights}
	w.notifyErrs = []error{domain.ErrTemporary}
	w.tick(1)
	w.want("lost, notice failed", "send")
	w.tick(20)
	w.want("told once, no more sends", "", domain.NoticeRightsLost)
	if err := w.ChannelRightsChanged(t.Context(), channel, false); err != nil {
		t.Error(err)
	}
	w.want("already known", "")
	w.must(w.ChannelRightsChanged(t.Context(), channel, true))
	w.tick(1)
	w.want("restored by an update", "send", domain.NoticeRightsRestored)

	// Rights are lost at the end of the stream: the post waits for them.
	w.removeErrs = []error{domain.ErrNoRights}
	delete(w.streams, "10")
	w.tick(10)
	w.want("cannot remove", "remove", domain.NoticeRightsLost)
	if !w.state(id).RemovePending {
		t.Error("the removal is forgotten")
	}
	w.rights = domain.ChatMember{Admin: true, CanPost: true, CanEdit: true, CanDelete: true}
	w.tick(6)
	w.want("restored by a check", "remove", domain.NoticeRightsRestored)
	if err := w.Refresh(t.Context(), id); err != nil {
		t.Error(err)
	}
}

func TestRemoveIsRetried(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	w.goLive("10")
	w.tick(1)
	w.removeErrs = []error{domain.ErrTemporary, domain.ErrTemporary}
	delete(w.streams, "10")
	w.tick(3)
	w.want("failed", "send remove")
	w.restart()
	w.goLive("10")
	w.tick(1)
	w.want("a new stream waits for the removal", "remove")
	w.tick(1)
	w.want("done", "remove send")
	w.removeErrs = []error{domain.ErrRejected}
	delete(w.streams, "10")
	w.tick(5)
	w.want("refused for good", "remove")
	if w.state(id).HasPost() {
		t.Error("the post must be forgotten")
	}
}

func TestChange(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	id := w.profile("10", channel)
	w.goLive("10")
	w.goLive("20")
	w.tick(1)
	w.want("start", "send")
	if err := w.Change(ctx, id, func(context.Context) error { return errBroken }); !errors.Is(err, errBroken) {
		t.Errorf("got %v", err)
	}
	w.want("a failed change keeps the post", "")

	w.must(w.Change(ctx, id, func(ctx context.Context) error { return w.store.SetTelegramChannel(ctx, id, channel2, "t") }))
	w.tick(1)
	w.want("another telegram channel", "remove send")
	if st := w.state(id); st.PostChannelID != channel2 {
		t.Errorf("state %+v", st)
	}
	w.removeErrs = []error{domain.ErrTemporary}
	err := w.Change(ctx, id, func(ctx context.Context) error {
		return w.store.SetTwitch(ctx, id, domain.TwitchUser{ID: "20", Login: "other"})
	})
	if !errors.Is(err, domain.ErrTemporary) {
		t.Errorf("the failure must be reported (FR-12): %v", err)
	}
	w.tick(1)
	w.want("another twitch channel", "remove remove send")

	w.removeErrs = []error{domain.ErrTemporary}
	_ = w.Change(ctx, id, func(ctx context.Context) error { return w.store.SetEnabled(ctx, id, false) })
	w.tick(3)
	w.want("disabled", "remove remove")
	w.must(w.store.SetEnabled(ctx, id, true))
	w.must(w.Refresh(ctx, id))
	if len(w.wake) != 1 {
		t.Error("enabling must ask for a poll")
	}
	w.tick(1)
	w.want("enabled during a stream", "send")
}

func TestStaleObservationIsIgnored(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	w.must(w.process(t.Context(), id, observation{known: true, twitchID: "old", live: true}))
	w.want("the channel was changed during the request", "")
}

func TestTakeDown(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	w.goLive("10")
	w.tick(1)
	w.removeErrs = []error{domain.ErrTemporary}
	if err := w.TakeDown(t.Context(), id); !errors.Is(err, domain.ErrTemporary) {
		t.Errorf("got %v", err)
	}
	w.tick(10)
	w.want("removed and not published again", "send remove remove")
}

func TestRefreshAfterRestart(t *testing.T) {
	w := newWorld(t)
	id := w.profile("10", channel)
	w.goLive("10")
	w.tick(1)
	w.restart()
	w.must(w.store.SetPostTemplate(t.Context(), id, "new"))
	w.must(w.Refresh(t.Context(), id))
	w.want("refreshed", "send caption")
	if d := w.posts[len(w.posts)-1]; d.ChannelName != "My" || d.Template != "new" {
		t.Errorf("post data %+v", d)
	}
	w.must(w.store.SetPostTemplate(t.Context(), id, "newer"))
	w.editErrs = []error{domain.ErrTemporary}
	if err := w.Refresh(t.Context(), id); !errors.Is(err, domain.ErrTemporary) {
		t.Errorf("got %v", err)
	}
}

func TestDelete(t *testing.T) {
	for name, tc := range map[string]struct {
		errs    []error
		removed bool
		calls   string
	}{
		"removed":     {nil, true, "send remove"},
		"second try":  {[]error{domain.ErrTemporary}, true, "send remove remove"},
		"unavailable": {[]error{domain.ErrTemporary, domain.ErrTemporary}, false, "send remove remove"},
		"no rights":   {[]error{domain.ErrNoRights}, false, "send remove"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			id := w.profile("10", channel)
			w.goLive("10")
			w.tick(1)
			w.removeErrs = tc.errs
			removed, err := w.Delete(t.Context(), id, func(ctx context.Context) error { return w.store.DeleteProfile(ctx, id) })
			w.must(err)
			if removed != tc.removed {
				t.Errorf("removed %v", removed)
			}
			w.tick(2)
			w.want("deleted", tc.calls)
			if _, err := w.store.Profile(t.Context(), id); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("got %v", err)
			}
		})
	}
}

// FR-35: posts published at the same moment are updated at different times.
func TestUpdatesAreSpread(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	now := start
	m := New(Options{UpdateInterval: 5 * time.Minute, Now: func() time.Time { return now }})
	perMinute := map[int]int{}
	for id := range int64(50) {
		last := start
		for minute := 1; minute <= 20; minute++ {
			now = start.Add(time.Duration(minute) * time.Minute)
			j := &job{Monitor: m, p: domain.Profile{ID: id}, st: domain.StreamState{LastPostUpdateAt: last}}
			if j.updateDue() {
				if minute > 5 && now.Sub(last) != 5*time.Minute {
					t.Errorf("profile %d waited %v", id, now.Sub(last))
				}
				last = now
				perMinute[minute]++
			}
		}
	}
	for minute := 1; minute <= 20; minute++ {
		if n := perMinute[minute]; n < 5 || n > 15 {
			t.Errorf("minute %d: %d updates of 50", minute, n)
		}
	}
}

func TestRunPollsAndStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		polls := 0
		m := New(Options{Store: countingStore{n: &polls}, PollInterval: time.Minute, UpdateInterval: time.Minute})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- m.Run(ctx) }()
		<-time.After(2*time.Minute + time.Second) // virtual time
		synctest.Wait()
		if polls != 3 {
			t.Errorf("polls %d", polls)
		}
		m.pollSoon()
		m.pollSoon()
		<-time.After(10 * time.Second)
		synctest.Wait()
		if polls != 4 {
			t.Errorf("polls after a wake %d", polls)
		}
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

type countingStore struct {
	domain.StreamStore
	n *int
}

func (c countingStore) WatchedProfiles(context.Context) ([]domain.ProfileStatus, error) {
	*c.n++
	return nil, nil
}

func TestLocks(t *testing.T) {
	l := newLocks()
	unlock, ok := l.try(1)
	if !ok {
		t.Fatal("must be free")
	}
	if _, ok := l.try(1); ok {
		t.Error("must be busy")
	}
	other, err := l.lock(t.Context(), 2)
	if err != nil {
		t.Error("profiles must not wait for each other")
	}
	other()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.lock(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	unlock()
	if len(l.held) != 0 {
		t.Error("locks leak")
	}
}
