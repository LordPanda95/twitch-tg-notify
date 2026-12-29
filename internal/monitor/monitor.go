// Package monitor follows streams and decides when posts are published,
// updated and removed.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	defaultWorkers = 8
	// minPollGap limits polls requested by the menu.
	minPollGap = 5 * time.Second
	// operationTimeout bounds the work on one profile. It is longer than all
	// timeouts and retries of the services together.
	operationTimeout = 3 * time.Minute
	// goalTimeout is short when somebody waits for the result.
	goalTimeout     = 20 * time.Second
	fastGoalTimeout = 5 * time.Second
	saveAttempts    = 3
)

// Rights reads the rights of the bot in a channel.
type Rights interface {
	BotMember(ctx context.Context, chatID int64) (domain.ChatMember, error)
}

// Profiles is the part of domain.ProfileStore used here.
type Profiles interface {
	Profile(ctx context.Context, profileID int64) (domain.Profile, error)
	SetChannelOK(ctx context.Context, profileID int64, ok bool) (changed bool, err error)
}

// Options configures the monitor. All fields except Workers, Logger and Now are required.
type Options struct {
	Streams   domain.StreamSource
	Goals     domain.GoalSource
	Publisher domain.Publisher
	Rights    Rights
	Store     domain.StreamStore
	Profiles  Profiles
	Errors    domain.ErrorRecorder
	Notifier  domain.ProfileNotifier
	// FormatGoal returns the button text or an empty string.
	FormatGoal func(domain.Goal) string

	PollInterval         time.Duration
	UpdateInterval       time.Duration
	OfflineConfirmations int
	Workers              int
	Logger               *slog.Logger
	Now                  func() time.Time
}

// Monitor implements domain.PostController.
type Monitor struct {
	opts  Options
	log   *slog.Logger
	locks *locks
	slots chan struct{}
	wake  chan struct{}
	wg    sync.WaitGroup

	mu     sync.Mutex
	memory map[int64]*memory
}

var _ domain.PostController = (*Monitor)(nil)

// memory is what may be lost on restart. It is protected by the profile lock.
type memory struct {
	stream domain.Stream
	// fingerprint of the last text and buttons sent. It is empty after a
	// restart, so the first update always reaches Telegram (FR-45).
	fingerprint string
	// unsaved is a state that could not be written to the database.
	unsaved       *domain.StreamState
	notices       []domain.Notice
	lastError     string
	rightsChecked time.Time
	// imageAt is when the current picture was received. If the next update gets
	// the same one from the cache, imageRetry is when to ask again.
	imageAt, imageRetry time.Time
}

// New creates a monitor.
func New(opts Options) *Monitor {
	if opts.Workers <= 0 {
		opts.Workers = defaultWorkers
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Monitor{
		opts: opts, log: logging.Component(opts.Logger, "monitor"), locks: newLocks(),
		slots: make(chan struct{}, opts.Workers), wake: make(chan struct{}, 1), memory: map[int64]*memory{},
	}
}

// Run polls Twitch until ctx is cancelled, then waits for started operations.
func (m *Monitor) Run(ctx context.Context) error {
	defer m.wg.Wait()
	for {
		started := time.Now()
		m.poll(ctx)
		if !m.pause(ctx, started) {
			return nil
		}
	}
}

// pause waits for the next poll and returns false when it is time to stop.
func (m *Monitor) pause(ctx context.Context, started time.Time) bool {
	next := time.NewTimer(time.Until(started.Add(m.opts.PollInterval)))
	defer next.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-next.C:
		return true
	case <-m.wake:
	}
	gap := time.NewTimer(time.Until(started.Add(min(minPollGap, m.opts.PollInterval))))
	defer gap.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-gap.C:
		select {
		case <-m.wake: // requests made meanwhile are served by the same poll
		default:
		}
		return true
	}
}

// pollSoon asks for a poll without waiting for the interval.
func (m *Monitor) pollSoon() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// poll asks Twitch about all channels at once and hands profiles over to workers.
func (m *Monitor) poll(ctx context.Context) {
	watched, err := m.opts.Store.WatchedProfiles(ctx)
	if err != nil {
		m.log.ErrorContext(ctx, "profiles are unavailable", logging.Event("poll_failed"), logging.Err(err))
		return
	}
	var ids []string
	seen := map[string]bool{}
	for _, w := range watched {
		if id := w.Profile.TwitchUserID; w.Profile.Tracked() && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	var streams map[string]domain.Stream
	if len(ids) > 0 {
		// An error says nothing about the streams (FR-25).
		if streams, err = m.opts.Streams.Streams(ctx, ids); err != nil {
			if ctx.Err() != nil {
				return
			}
			m.log.WarnContext(ctx, "streams are unavailable", logging.Event("poll_failed"), logging.Err(err))
		}
	}
	for _, w := range watched {
		obs := observation{}
		// A channel linked after the request was built is not in the answer.
		if err == nil && seen[w.Profile.TwitchUserID] {
			obs.known, obs.twitchID = true, w.Profile.TwitchUserID
			obs.stream, obs.live = streams[obs.twitchID]
		}
		m.start(ctx, w.Profile.ID, obs)
	}
}

// observation is what a poll learned about a channel.
type observation struct {
	known    bool
	twitchID string
	live     bool
	stream   domain.Stream
}

// start processes a profile in the background. A profile that is still busy
// is skipped until the next poll and does not hold others.
func (m *Monitor) start(ctx context.Context, profileID int64, obs observation) {
	unlock, ok := m.locks.try(profileID)
	if !ok {
		return
	}
	m.wg.Go(func() {
		defer unlock()
		select {
		case m.slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-m.slots }()
		// A started operation is finished even if the bot is stopping (9.2).
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), operationTimeout)
		defer cancel()
		if err := m.process(work, profileID, obs); err != nil {
			m.log.WarnContext(work, "profile was not processed", logging.Event("profile_failed"), logging.Profile(profileID), logging.Err(err))
		}
	})
}

// job is the work on one profile under its lock.
type job struct {
	*Monitor
	p   domain.Profile
	st  domain.StreamState
	mem *memory
	// abandoned means a post was forgotten because it cannot be removed.
	abandoned bool
}

// load reads the current settings and state. The caller holds the lock.
func (m *Monitor) load(ctx context.Context, profileID int64) (*job, error) {
	p, err := m.opts.Profiles.Profile(ctx, profileID)
	if err != nil {
		return nil, err
	}
	j := &job{Monitor: m, p: p, mem: m.remember(profileID)}
	if j.mem.unsaved != nil {
		j.st = *j.mem.unsaved
		return j, j.save(ctx)
	}
	j.st, err = m.opts.Store.StreamState(ctx, profileID)
	return j, err
}

func (m *Monitor) remember(profileID int64) *memory {
	m.mu.Lock()
	defer m.mu.Unlock()
	mem := m.memory[profileID]
	if mem == nil {
		mem = &memory{}
		m.memory[profileID] = mem
	}
	return mem
}

func (m *Monitor) forget(profileID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.memory, profileID)
}

// save writes the state. If the database fails, the state is kept in memory:
// losing the ID of a published post would lead to a duplicate.
func (j *job) save(ctx context.Context) error {
	var err error
	for range saveAttempts {
		if err = j.opts.Store.SaveStreamState(ctx, j.st); err == nil {
			j.mem.unsaved = nil
			return nil
		}
	}
	st := j.st
	j.mem.unsaved = &st
	return fmt.Errorf("save stream state: %w", err)
}

// notify queues a notice and tries to deliver everything queued. Undelivered
// notices are repeated on the next poll.
func (j *job) notify(ctx context.Context, notices ...domain.Notice) {
	j.mem.notices = append(j.mem.notices, notices...)
	for len(j.mem.notices) > 0 {
		if err := j.opts.Notifier.Notify(ctx, j.p.ID, j.mem.notices[0]); err != nil {
			j.log.WarnContext(ctx, "notice was not delivered", logging.Event("notice_failed"), logging.Profile(j.p.ID), logging.Err(err))
			return
		}
		j.mem.notices = j.mem.notices[1:]
	}
}

// failed records an error for the operator panel, a repeated one only once.
func (j *job) failed(ctx context.Context, event string, err error) {
	j.log.WarnContext(ctx, "operation with a post failed", logging.Event(event), logging.Profile(j.p.ID), logging.Err(err))
	if j.mem.lastError == event {
		return
	}
	j.mem.lastError = event
	if err := j.opts.Errors.RecordProfileError(ctx, j.p.ID, event); err != nil {
		j.log.WarnContext(ctx, "error was not recorded", logging.Event("error_not_recorded"), logging.Profile(j.p.ID), logging.Err(err))
	}
}

func (m *Monitor) process(ctx context.Context, profileID int64, obs observation) error {
	j, err := m.load(ctx, profileID)
	if errors.Is(err, domain.ErrNotFound) {
		m.forget(profileID)
		return nil
	}
	if err != nil {
		return err
	}
	j.notify(ctx)

	if !j.p.Tracked() {
		return j.stopTracking(ctx)
	}
	j.checkRights(ctx)
	if j.st.HasPost() && (j.st.RemovePending || j.st.PostChannelID != j.p.TelegramChannelID) {
		if !j.p.ChannelOK && j.st.PostChannelID == j.p.TelegramChannelID {
			return nil // nothing can be done until the rights are back
		}
		if err := j.removePost(ctx); err != nil {
			return err
		}
	}
	// The channel may have been changed since the request.
	if !obs.known || obs.twitchID != j.p.TwitchUserID {
		return nil
	}
	if obs.live {
		return j.live(ctx, obs.stream)
	}
	return j.offline(ctx)
}

// stopTracking cleans up after a profile was disabled or blocked.
func (j *job) stopTracking(ctx context.Context) error {
	if j.st.HasPost() {
		if err := j.removePost(ctx); err != nil {
			return err
		}
	}
	return j.reset(ctx)
}

// reset forgets the stream. A post waiting for removal is kept.
func (j *job) reset(ctx context.Context) error {
	next := domain.StreamState{ProfileID: j.p.ID}
	if j.st.HasPost() {
		next.PostChannelID, next.PostMessageID, next.RemovePending = j.st.PostChannelID, j.st.PostMessageID, true
	}
	j.mem.stream, j.mem.fingerprint = domain.Stream{}, ""
	if next == j.st {
		return nil
	}
	j.st = next
	return j.save(ctx)
}

func (j *job) live(ctx context.Context, s domain.Stream) error {
	before := j.st
	if !j.st.IsLive {
		j.st = domain.StreamState{ProfileID: j.p.ID, IsLive: true, StartedAt: s.StartedAt}
		j.log.InfoContext(ctx, "stream started", logging.Event("stream_started"), logging.Profile(j.p.ID))
	}
	// The post survives a short interruption even if the stream ID is new (FR-26).
	j.observe(ctx, s)
	j.st.OfflineCount = 0
	if j.st != before {
		if err := j.save(ctx); err != nil {
			return err
		}
	}
	switch {
	case !j.p.ChannelOK:
		return nil
	case !j.st.HasPost():
		return j.publish(ctx)
	case j.updateDue():
		return j.update(ctx, goalTimeout)
	case !j.mem.imageRetry.IsZero() && j.opts.Now().After(j.mem.imageRetry):
		return j.update(ctx, keepGoal)
	}
	return nil
}

func (j *job) observe(ctx context.Context, s domain.Stream) {
	j.mem.stream = s
	j.st.StreamID, j.st.Title, j.st.Game = s.ID, s.Title, s.Game
	if s.UserLogin == "" || s.UserLogin == j.p.TwitchLogin {
		return
	}
	if err := j.opts.Store.UpdateTwitchLogin(ctx, j.p.ID, s.UserLogin); err != nil {
		j.log.WarnContext(ctx, "login was not updated", logging.Event("login_update_failed"), logging.Profile(j.p.ID), logging.Err(err))
		return
	}
	j.p.TwitchLogin = s.UserLogin
}

// updateDue splits time into intervals shifted differently for every profile,
// so updates do not come all at once (FR-35). A post is due when a new interval
// has begun since its last update, that is at least once per UpdateInterval.
func (j *job) updateDue() bool {
	interval := j.opts.UpdateInterval.Milliseconds()
	shift := j.p.ID * 618 % 1000 * interval / 1000 // the golden ratio spreads neighbours apart
	number := func(t time.Time) int64 { return (t.UnixMilli() + shift) / interval }
	return number(j.opts.Now()) > number(j.st.LastPostUpdateAt)
}

func (j *job) offline(ctx context.Context) error {
	if !j.st.IsLive {
		return nil
	}
	j.st.OfflineCount++
	if j.st.OfflineCount < j.opts.OfflineConfirmations {
		return j.save(ctx)
	}
	j.log.InfoContext(ctx, "stream ended", logging.Event("stream_ended"), logging.Profile(j.p.ID))
	// A post without a known ID may have been left in the channel (FR-44).
	lost := !j.st.HasPost() && !j.st.PostRemoved && (j.st.SendAttempts > 0 || !j.st.SendStartedAt.IsZero())
	if err := j.reset(ctx); err != nil {
		return err
	}
	if lost {
		j.notify(ctx, domain.NoticeOutcomeUnknown)
	}
	if j.st.HasPost() && j.p.ChannelOK {
		return j.removePost(ctx)
	}
	return nil
}
