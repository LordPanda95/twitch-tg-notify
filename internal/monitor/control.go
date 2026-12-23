package monitor

import (
	"context"
	"errors"
	"fmt"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const deleteAttempts = 2

// locked runs fn on a profile under its lock. Once started, the work is not
// interrupted by the caller.
func (m *Monitor) locked(ctx context.Context, action string, profileID int64, fn func(context.Context, *job) error) error {
	unlock, err := m.locks.lock(ctx, profileID)
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), operationTimeout)
	defer cancel()
	j, err := m.load(ctx, profileID)
	if err == nil {
		err = fn(ctx, j)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	return nil
}

// Refresh implements domain.PostController. Without a post it asks for a poll,
// so a profile enabled during a stream gets its post at once.
func (m *Monitor) Refresh(ctx context.Context, profileID int64) error {
	return m.locked(ctx, "refresh post", profileID, func(ctx context.Context, j *job) error {
		if !j.st.HasPost() {
			m.pollSoon()
			return nil
		}
		if j.st.RemovePending || !j.st.IsLive {
			return nil
		}
		if !j.p.ChannelOK {
			return domain.ErrNoRights
		}
		if j.mem.stream.ID == "" { // nothing was polled since the start
			streams, err := m.opts.Streams.Streams(ctx, []string{j.p.TwitchUserID})
			if err != nil {
				return err
			}
			s, live := streams[j.p.TwitchUserID]
			if !live {
				return nil // the next polls will find out whether the stream has ended
			}
			j.observe(ctx, s)
		}
		return j.update(ctx, fastGoalTimeout)
	})
}

// Change implements domain.PostController.
func (m *Monitor) Change(ctx context.Context, profileID int64, mutate func(context.Context) error) error {
	return m.locked(ctx, "change profile", profileID, func(ctx context.Context, j *job) error {
		if err := mutate(ctx); err != nil {
			return err
		}
		defer m.pollSoon()
		p, err := m.opts.Profiles.Profile(ctx, profileID)
		if err != nil {
			return err
		}
		j.p = p
		if err := j.reset(ctx); err != nil {
			return err
		}
		if !j.st.HasPost() {
			return nil
		}
		return j.removePost(ctx)
	})
}

// TakeDown implements domain.PostController.
func (m *Monitor) TakeDown(ctx context.Context, profileID int64) error {
	return m.locked(ctx, "take down post", profileID, func(ctx context.Context, j *job) error {
		if j.st.IsLive && !j.st.PostRemoved {
			j.st.PostRemoved = true
			if err := j.save(ctx); err != nil {
				return err
			}
		}
		if !j.st.HasPost() {
			return nil
		}
		return j.removePost(ctx)
	})
}

// PublishAgain implements domain.PostController. It returns ErrNotFound if
// there is nothing to publish any more.
func (m *Monitor) PublishAgain(ctx context.Context, profileID int64) error {
	return m.locked(ctx, "publish again", profileID, func(ctx context.Context, j *job) error {
		if !j.p.Tracked() || !j.st.IsLive || j.st.HasPost() || j.st.PostRemoved || j.st.SendAttempts < maxUnknownSends {
			return domain.ErrNotFound
		}
		j.st.SendAttempts = maxUnknownSends - 1
		defer m.pollSoon()
		return j.save(ctx)
	})
}

// ChannelRightsChanged implements domain.PostController.
func (m *Monitor) ChannelRightsChanged(ctx context.Context, channelID int64, ok bool) error {
	ids, err := m.opts.Store.ProfilesByChannel(ctx, channelID)
	if err != nil {
		return fmt.Errorf("find profiles of channel: %w", err)
	}
	var failed []error
	for _, id := range ids {
		err := m.locked(ctx, "change channel rights", id, func(ctx context.Context, j *job) error {
			if j.p.TelegramChannelID == channelID {
				j.setRights(ctx, ok)
			}
			return nil
		})
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			failed = append(failed, err)
		}
	}
	if ok && len(ids) > 0 {
		m.pollSoon()
	}
	return errors.Join(failed...)
}

// Delete implements domain.PostController.
func (m *Monitor) Delete(ctx context.Context, profileID int64, erase func(context.Context) error) (postRemoved bool, err error) {
	err = m.locked(ctx, "delete profile", profileID, func(ctx context.Context, j *job) error {
		for range deleteAttempts {
			if !j.st.HasPost() {
				break
			}
			j.p.Enabled = false   // no rights means the post will never be removed
			_ = j.removePost(ctx) // logged inside, the result is read from the state
		}
		postRemoved = !j.st.HasPost() && !j.abandoned
		if err := erase(ctx); err != nil {
			return err
		}
		m.forget(profileID)
		m.log.InfoContext(ctx, "profile deleted", logging.Event("profile_deleted"), logging.Profile(profileID))
		return nil
	})
	return postRemoved, err
}
