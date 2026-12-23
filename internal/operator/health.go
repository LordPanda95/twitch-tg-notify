package operator

import (
	"sync"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

// outageAlert is how long a service must be down before the operator is told.
const outageAlert = 10 * time.Minute

// Health implements domain.HealthReporter.
type Health struct {
	now      func() time.Time
	mu       sync.Mutex
	services map[domain.Service]*service
}

type service struct {
	seen      bool
	downSince time.Time // zero while the service works
	alerted   bool
	// recovered is the length of a finished outage nobody was told about yet.
	recovered time.Duration
}

var _ domain.HealthReporter = (*Health)(nil)

// NewHealth creates a tracker. Now may be nil.
func NewHealth(now func() time.Time) *Health {
	if now == nil {
		now = time.Now
	}
	return &Health{now: now, services: map[domain.Service]*service{
		domain.ServiceTwitch: {}, domain.ServiceTelegram: {}, domain.ServiceDonatty: {},
	}}
}

// Report implements domain.HealthReporter.
func (h *Health) Report(name domain.Service, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.services[name]
	if s == nil {
		return
	}
	s.seen = true
	switch {
	case err != nil:
		if s.downSince.IsZero() {
			s.downSince = h.now()
		}
	case !s.downSince.IsZero():
		down := h.now().Sub(s.downSince)
		// A failure of Telegram can only be reported after it is over.
		if s.alerted || name == domain.ServiceTelegram && down >= outageAlert {
			s.recovered = down
		}
		s.downSince, s.alerted = time.Time{}, false
	}
}

// Icon returns the status for the panel.
func (h *Health) Icon(name domain.Service) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch s := h.services[name]; {
	case s == nil || !s.seen:
		return "—"
	case s.downSince.IsZero():
		return "✅"
	}
	return "❌"
}

type change struct {
	service domain.Service
	up      bool
	down    time.Duration
}

// changes returns outages and recoveries the operator does not know about.
// Told confirms that a change was delivered.
func (h *Health) changes() []change {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []change
	for _, name := range []domain.Service{domain.ServiceTwitch, domain.ServiceTelegram, domain.ServiceDonatty} {
		s := h.services[name]
		if s.recovered > 0 {
			out = append(out, change{service: name, up: true, down: s.recovered})
		}
		if name == domain.ServiceTelegram || s.alerted || s.downSince.IsZero() {
			continue
		}
		if down := h.now().Sub(s.downSince); down >= outageAlert {
			out = append(out, change{service: name, down: down})
		}
	}
	return out
}

func (h *Health) told(c change) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.services[c.service]
	if c.up {
		s.recovered = 0
	} else if !s.downSince.IsZero() {
		s.alerted = true
	}
}
