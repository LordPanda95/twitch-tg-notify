package twitch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
)

const (
	maxBatch   = 100
	typeStream = "live"
)

type streamEntry struct {
	ID           string `json:"id"`
	UserID       string `json:"user_id"`
	UserLogin    string `json:"user_login"`
	UserName     string `json:"user_name"`
	GameName     string `json:"game_name"`
	Type         string `json:"type"`
	Title        string `json:"title"`
	StartedAt    string `json:"started_at"`
	ThumbnailURL string `json:"thumbnail_url"`
}

// Streams implements domain.StreamSource.
func (c *Client) Streams(ctx context.Context, userIDs []string) (map[string]domain.Stream, error) {
	ids := slices.Clone(userIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > 0 && ids[0] == "" {
		// Twitch would ignore the filter and return streams of strangers.
		return nil, errors.New("get streams: empty user ID")
	}
	result := make(map[string]domain.Stream)
	for batch := range slices.Chunk(ids, maxBatch) {
		query := url.Values{"user_id": batch, "first": {strconv.Itoa(maxBatch)}}
		var streams []domain.Stream
		err := c.sendAsApp(ctx, request{url: streamsEndpoint + "?" + query.Encode(), limit: maxAPIResponse, decode: func(data []byte) (err error) {
			streams, err = decodeStreams(data, batch)
			return err
		}})
		if err != nil {
			return nil, fmt.Errorf("get streams: %w", err)
		}
		for _, s := range streams {
			result[s.UserID] = s
		}
	}
	return result, nil
}

// decodeStreams rejects the whole response if anything in it is wrong: a lost
// entry would look like the end of a stream. The batch must be sorted.
func decodeStreams(data []byte, batch []string) ([]domain.Stream, error) {
	var resp struct {
		Data *[]streamEntry `json:"data"`
	}
	if json.Unmarshal(data, &resp) != nil || resp.Data == nil {
		return nil, errMalformed
	}
	streams := make([]domain.Stream, 0, len(*resp.Data))
	for _, e := range *resp.Data {
		if _, requested := slices.BinarySearch(batch, e.UserID); !requested || e.ID == "" || !validLogin(e.UserLogin) {
			return nil, errMalformed
		}
		// Twitch leaves the type empty if it failed to determine it.
		if e.Type != "" && e.Type != typeStream {
			continue
		}
		var started time.Time
		if e.StartedAt != "" {
			var err error
			if started, err = time.Parse(time.RFC3339, e.StartedAt); err != nil {
				return nil, errMalformed
			}
		}
		streams = append(streams, domain.Stream{
			ID:           e.ID,
			UserID:       e.UserID,
			UserLogin:    e.UserLogin,
			UserName:     e.UserName,
			Title:        e.Title,
			Game:         e.GameName,
			ThumbnailURL: e.ThumbnailURL,
			StartedAt:    started,
		})
	}
	return streams, nil
}
