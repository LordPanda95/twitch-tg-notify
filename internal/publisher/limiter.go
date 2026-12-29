package publisher

import (
	"context"
	"sync"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const (
	defaultGlobalInterval = time.Second / 25
	defaultChatInterval   = time.Second
	// maxPause is the longest pause a request waits for instead of failing.
	maxPause      = 30 * time.Second
	sweepInterval = time.Minute
)

// limiter spaces requests evenly: one per globalInterval for the bot and one per
// chatInterval for a chat. Even spacing leaves no room for bursts.
type limiter struct {
	globalInterval time.Duration
	chatInterval   time.Duration

	mu          sync.Mutex
	slot        time.Time // next free moment for the whole bot
	pausedUntil time.Time
	chats       map[int64]*chatLimit
	sweptAt     time.Time
}

type chatLimit struct {
	turn        chan struct{} // held by the first request in the queue
	users       int
	next        time.Time
	pausedUntil time.Time
}

func newLimiter(l Limits) *limiter {
	if l.GlobalInterval <= 0 {
		l.GlobalInterval = defaultGlobalInterval
	}
	if l.ChatInterval <= 0 {
		l.ChatInterval = defaultChatInterval
	}
	return &limiter{globalInterval: l.GlobalInterval, chatInterval: l.ChatInterval, chats: map[int64]*chatLimit{}}
}

// wait blocks until a request may be sent. Zero chatID means the request is not
// tied to a chat. It returns *domain.RetryAfterError at once if a pause requested
// by Telegram is too long to wait for, and the context error on cancellation.
func (l *limiter) wait(ctx context.Context, chatID int64) error {
	// A request without a chat gets a private entry: only the global limits matter.
	chat := &chatLimit{}
	if chatID != 0 {
		chat = l.acquire(chatID)
		defer l.release(chat)
		select {
		case chat.turn <- struct{}{}:
			defer func() { <-chat.turn }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		l.mu.Lock()
		now := time.Now()
		pause := later(l.pausedUntil, chat.pausedUntil)
		ready := later(pause, chat.next)
		l.mu.Unlock()

		if left := pause.Sub(now); left > 0 && !worthWaiting(ctx, left) {
			return &domain.RetryAfterError{After: left}
		}
		if ready.After(now) {
			if err := sleep(ctx, ready.Sub(now)); err != nil {
				return err
			}
			continue
		}

		l.mu.Lock()
		at := later(time.Now(), l.slot)
		l.slot = at.Add(l.globalInterval)
		l.mu.Unlock()
		if err := sleep(ctx, time.Until(at)); err != nil {
			return err
		}

		// A pause may have started while this request was waiting for its slot.
		l.mu.Lock()
		now = time.Now()
		if later(l.pausedUntil, chat.pausedUntil).After(now) {
			l.mu.Unlock()
			continue
		}
		chat.next = now.Add(l.chatInterval)
		l.mu.Unlock()
		return nil
	}
}

// pause stops requests to a chat, or all requests if chatID is zero.
func (l *limiter) pause(chatID int64, d time.Duration) {
	if chatID == 0 {
		l.mu.Lock()
		l.pausedUntil = later(l.pausedUntil, time.Now().Add(d))
		l.mu.Unlock()
		return
	}
	chat := l.acquire(chatID)
	defer l.release(chat)
	l.mu.Lock()
	chat.pausedUntil = later(chat.pausedUntil, time.Now().Add(d))
	l.mu.Unlock()
}

func (l *limiter) acquire(chatID int64) *chatLimit {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep()
	chat := l.chats[chatID]
	if chat == nil {
		chat = &chatLimit{turn: make(chan struct{}, 1)}
		l.chats[chatID] = chat
	}
	chat.users++
	return chat
}

func (l *limiter) release(chat *chatLimit) {
	l.mu.Lock()
	chat.users--
	l.mu.Unlock()
}

// sweep forgets idle chats, l.mu must be held.
func (l *limiter) sweep() {
	now := time.Now()
	if now.Sub(l.sweptAt) < sweepInterval {
		return
	}
	l.sweptAt = now
	for id, chat := range l.chats {
		if chat.users == 0 && !later(chat.next, chat.pausedUntil).After(now) {
			delete(l.chats, id)
		}
	}
}

// worthWaiting reports whether a pause is short and ends before the deadline.
func worthWaiting(ctx context.Context, pause time.Duration) bool {
	if pause > maxPause {
		return false
	}
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) > pause
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
