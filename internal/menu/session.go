package menu

import (
	"sync"
	"time"
)

const (
	// Limits of actions per user (9.1).
	actionInterval = time.Second
	actionBurst    = 10

	sessionTTL = 24 * time.Hour
	sweepEvery = 1000
)

type inputKind int

const (
	inputNone inputKind = iota
	inputTemplate
	inputImage
	inputDonateURL
)

// input is a value the bot is waiting for. It is lost on restart (FR-7).
type input struct {
	kind      inputKind
	profileID int64
}

// session is what the bot remembers about a user between actions. It holds no
// rights: they are read from the database on every action.
type session struct {
	mu        sync.Mutex
	input     input
	profileID int64
	menuID    int64
	// keyboard is true while the reply keyboard is shown by the message requestID.
	keyboard  bool
	requestID int64
}

func (s *session) close() { s.mu.Unlock() }

type quota struct {
	tokens  float64
	updated time.Time
	refused bool
	session *session
}

type sessions struct {
	now   func() time.Time
	mu    sync.Mutex
	users map[int64]*quota
	calls int
}

func newSessions(now func() time.Time) *sessions {
	return &sessions{now: now, users: map[int64]*quota{}}
}

func (s *sessions) get(userID int64, now time.Time) *quota {
	q := s.users[userID]
	if q == nil {
		q = &quota{tokens: actionBurst, updated: now, session: &session{}}
		s.users[userID] = q
	}
	return q
}

// allow spends one action. First is true for the first refusal in a row.
func (s *sessions) allow(userID int64) (allowed, first bool) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep(now)
	q := s.get(userID, now)
	q.tokens = min(actionBurst, q.tokens+float64(now.Sub(q.updated))/float64(actionInterval))
	q.updated = now
	if q.tokens < 1 {
		first = !q.refused
		q.refused = true
		return false, first
	}
	q.tokens--
	q.refused = false
	return true, false
}

// open returns the locked session of a user.
func (s *sessions) open(userID int64) *session {
	s.mu.Lock()
	q := s.get(userID, s.now())
	s.mu.Unlock()
	q.session.mu.Lock()
	return q.session
}

// sweep drops sessions of users who have not been seen for a day.
func (s *sessions) sweep(now time.Time) {
	if s.calls++; s.calls%sweepEvery != 0 {
		return
	}
	for id, q := range s.users {
		if now.Sub(q.updated) > sessionTTL {
			delete(s.users, id)
		}
	}
}
