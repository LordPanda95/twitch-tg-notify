package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

// Columns are nullable because profiles are joined with an optional state.
const stateColumns = `s.is_live, s.stream_id, s.title, s.game, s.started_at, s.goal_text, s.goal_failures, s.image_hash,
	s.post_channel_id, s.post_message_id, s.send_started_at, s.send_attempts, s.post_removed, s.remove_pending,
	s.offline_count, s.last_post_update_at`

type stateRow struct {
	live, removed, pending                            sql.NullBool
	streamID, title, game, goal, image                sql.NullString
	failures, channel, message, attempts, offlineSeen sql.NullInt64
	started, send, updated                            sql.NullTime
}

func (r *stateRow) dest() []any {
	return []any{
		&r.live, &r.streamID, &r.title, &r.game, &r.started, &r.goal, &r.failures, &r.image, &r.channel, &r.message,
		&r.send, &r.attempts, &r.removed, &r.pending, &r.offlineSeen, &r.updated,
	}
}

func (r *stateRow) state(profileID int64) domain.StreamState {
	return domain.StreamState{
		ProfileID: profileID, IsLive: r.live.Bool, StreamID: r.streamID.String, Title: r.title.String, Game: r.game.String,
		StartedAt: utc(r.started), GoalText: r.goal.String, GoalFailures: int(r.failures.Int64), ImageHash: r.image.String,
		PostChannelID: r.channel.Int64, PostMessageID: r.message.Int64, SendStartedAt: utc(r.send),
		SendAttempts: int(r.attempts.Int64), PostRemoved: r.removed.Bool, RemovePending: r.pending.Bool,
		OfflineCount: int(r.offlineSeen.Int64), LastPostUpdateAt: utc(r.updated),
	}
}

// StreamState implements domain.StreamStore.
func (s *Store) StreamState(ctx context.Context, profileID int64) (domain.StreamState, error) {
	var r stateRow
	err := s.read.QueryRowContext(ctx, "SELECT "+stateColumns+" FROM stream_state s WHERE s.profile_id = ?", profileID).Scan(r.dest()...)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.StreamState{}, fmt.Errorf("get stream state: %w", err)
	}
	return r.state(profileID), nil
}

// SaveStreamState implements domain.StreamStore.
func (s *Store) SaveStreamState(ctx context.Context, st domain.StreamState) error {
	_, err := execRows(ctx, s.write, `INSERT INTO stream_state (profile_id, is_live, stream_id, title, game, started_at, goal_text,
		goal_failures, image_hash, post_channel_id, post_message_id, send_started_at, send_attempts, post_removed,
		remove_pending, offline_count, last_post_update_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (profile_id) DO UPDATE SET is_live = excluded.is_live, stream_id = excluded.stream_id,
		title = excluded.title, game = excluded.game, started_at = excluded.started_at, goal_text = excluded.goal_text,
		goal_failures = excluded.goal_failures, image_hash = excluded.image_hash, post_channel_id = excluded.post_channel_id,
		post_message_id = excluded.post_message_id, send_started_at = excluded.send_started_at,
		send_attempts = excluded.send_attempts, post_removed = excluded.post_removed, remove_pending = excluded.remove_pending,
		offline_count = excluded.offline_count, last_post_update_at = excluded.last_post_update_at`,
		st.ProfileID, st.IsLive, strNull(st.StreamID), strNull(st.Title), strNull(st.Game), tsNull(st.StartedAt),
		strNull(st.GoalText), st.GoalFailures, strNull(st.ImageHash), intNull(st.PostChannelID), intNull(st.PostMessageID),
		tsNull(st.SendStartedAt), st.SendAttempts, st.PostRemoved, st.RemovePending, st.OfflineCount, tsNull(st.LastPostUpdateAt))
	if err != nil {
		return fmt.Errorf("save stream state: %w", err)
	}
	return nil
}

func (s *Store) statuses(ctx context.Context, query string, args ...any) (_ []domain.ProfileStatus, err error) {
	rows, err := s.read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list profiles: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var out []domain.ProfileStatus
	for rows.Next() {
		var p profileRow
		var st stateRow
		if err := rows.Scan(append(p.dest(), st.dest()...)...); err != nil {
			return nil, fmt.Errorf("scan profile: %w", err)
		}
		out = append(out, domain.ProfileStatus{Profile: p.profile(), State: st.state(p.p.ID)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list profiles: %w", err)
	}
	return out, nil
}

// WatchedProfiles implements domain.StreamStore.
func (s *Store) WatchedProfiles(ctx context.Context) ([]domain.ProfileStatus, error) {
	return s.statuses(ctx, "SELECT "+profileColumns+", "+stateColumns+` FROM profiles p
		LEFT JOIN stream_state s ON s.profile_id = p.id
		WHERE (p.enabled = 1 AND p.blocked = 0 AND p.twitch_user_id IS NOT NULL AND p.telegram_channel_id IS NOT NULL)
		OR s.post_message_id IS NOT NULL OR s.send_started_at IS NOT NULL ORDER BY p.id`)
}

// UpdateTwitchLogin implements domain.StreamStore.
func (s *Store) UpdateTwitchLogin(ctx context.Context, profileID int64, login string) error {
	err := execOne(ctx, s.write, "UPDATE profiles SET twitch_login = ? WHERE id = ? AND twitch_user_id IS NOT NULL", login, profileID)
	if err != nil {
		return fmt.Errorf("update twitch login: %w", err)
	}
	return nil
}

// ProfilesByChannel implements domain.StreamStore.
func (s *Store) ProfilesByChannel(ctx context.Context, channelID int64) ([]int64, error) {
	return s.ids(ctx, "SELECT id FROM profiles WHERE telegram_channel_id = ? ORDER BY id", channelID)
}
