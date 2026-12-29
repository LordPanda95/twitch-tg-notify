package monitor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	// maxUnknownSends is how many sends of one stream may stay unanswered
	// before the owner is asked (FR-30).
	maxUnknownSends = 2
	// maxGoalFailures hides the progress (FR-39).
	maxGoalFailures = 3

	placeholderKey = "placeholder"
	// previewCache is how long Twitch returns the same screenshot (FR-34), and
	// previewWait is how long a new one is awaited after that: servers of Twitch
	// do not get it at the same time.
	previewCache = 5 * time.Minute
	previewWait  = 5 * time.Minute
	// keepGoal instead of a timeout means that the progress is not requested.
	keepGoal = time.Duration(0)
)

// publish sends a post of the current stream if it is allowed.
func (j *job) publish(ctx context.Context) error {
	if !j.st.SendStartedAt.IsZero() {
		// Nobody else holds the lock, so the bot was stopped during a send.
		if err := j.sendLost(ctx); err != nil {
			return err
		}
	}
	if j.st.PostRemoved || j.st.SendAttempts >= maxUnknownSends {
		return nil
	}
	j.loadGoal(ctx, fastGoalTimeout)
	post, err := j.render()
	if err != nil {
		j.failed(ctx, "post_render_failed", err)
		return j.save(ctx)
	}
	image, key := j.image(ctx)

	j.st.SendStartedAt = j.opts.Now()
	if err := j.save(ctx); err != nil {
		// Without the mark a crash could go unnoticed, so nothing is sent.
		j.st.SendStartedAt = time.Time{}
		*j.mem.unsaved = j.st
		return err
	}
	started := time.Now()
	ref, err := j.opts.Publisher.Send(ctx, j.p.TelegramChannelID, post, image)
	if errors.Is(err, domain.ErrOutcomeUnknown) {
		j.failed(ctx, "post_outcome_unknown", err)
		return j.sendLost(ctx)
	}
	j.st.SendStartedAt = time.Time{}
	if err != nil {
		return j.postFailed(ctx, "post_publish_failed", err)
	}
	j.st.PostChannelID, j.st.PostMessageID = ref.ChannelID, ref.MessageID
	j.st.ImageHash, j.st.LastPostUpdateAt = key, j.opts.Now()
	j.mem.fingerprint, j.mem.lastError = fingerprint(post), ""
	j.mem.imageAt, j.mem.imageRetry = j.opts.Now(), time.Time{}
	err = j.save(ctx)
	j.log.InfoContext(ctx, "post published", logging.Event("post_published"), logging.Profile(j.p.ID), logging.Since(time.Since(started)))
	if j.st.SendAttempts > 0 {
		j.notify(ctx, domain.NoticePossibleDuplicate)
	}
	return err
}

// sendLost counts a send without an answer (FR-46).
func (j *job) sendLost(ctx context.Context) error {
	j.st.SendStartedAt = time.Time{}
	j.st.SendAttempts++
	err := j.save(ctx)
	if j.st.SendAttempts >= maxUnknownSends {
		j.notify(ctx, domain.NoticePublishStopped)
	}
	return err
}

// update brings the post up to date with one request (FR-34).
func (j *job) update(ctx context.Context, goalWait time.Duration) error {
	j.mem.imageRetry = time.Time{}
	if goalWait != keepGoal {
		j.loadGoal(ctx, goalWait)
	}
	post, err := j.render()
	if err != nil {
		j.st.LastPostUpdateAt = j.opts.Now()
		j.failed(ctx, "post_render_failed", err)
		return j.save(ctx)
	}
	image, key := j.image(ctx)
	// An update often comes a moment before the cache of Twitch expires. Without
	// more requests the screenshot would change at every second update only.
	now, expires := j.opts.Now(), j.mem.imageAt.Add(previewCache)
	switch {
	case key != j.st.ImageHash:
		j.mem.imageAt = now
	case now.Before(expires):
		j.mem.imageRetry = expires
	case now.Before(expires.Add(previewWait)):
		j.mem.imageRetry = now
	}
	text := fingerprint(post)
	ref := domain.PostRef{ChannelID: j.st.PostChannelID, MessageID: j.st.PostMessageID}
	started := time.Now()
	switch {
	case key != j.st.ImageHash:
		err = j.opts.Publisher.EditMedia(ctx, ref, post, image)
	case text != j.mem.fingerprint:
		err = j.opts.Publisher.EditCaption(ctx, ref, post)
	default: // nothing has changed (FR-36)
		j.st.LastPostUpdateAt = j.opts.Now()
		return j.save(ctx)
	}
	if err != nil {
		return j.postFailed(ctx, "post_update_failed", err)
	}
	j.st.ImageHash, j.st.LastPostUpdateAt = key, j.opts.Now()
	j.mem.fingerprint, j.mem.lastError = text, ""
	j.log.InfoContext(ctx, "post updated", logging.Event("post_updated"), logging.Profile(j.p.ID), logging.Since(time.Since(started)))
	return j.save(ctx)
}

// postFailed saves the consequences of a failed send or edit and returns the error.
func (j *job) postFailed(ctx context.Context, event string, err error) error {
	switch {
	case errors.Is(err, domain.ErrPostNotFound):
		// Deleted by hand: do not publish it again during this stream (FR-42).
		j.dropPost()
		j.st.PostRemoved = true
		j.log.InfoContext(ctx, "post was deleted by hand", logging.Event("post_gone"), logging.Profile(j.p.ID))
		return j.save(ctx)
	case errors.Is(err, domain.ErrNoRights):
		j.setRights(ctx, false)
	case errors.Is(err, domain.ErrRejected) && j.st.HasPost():
		// The same request would be refused again, wait for the next interval.
		j.st.LastPostUpdateAt = j.opts.Now()
	}
	j.failed(ctx, event, err)
	return errors.Join(err, j.save(ctx))
}

func (j *job) dropPost() {
	j.st.PostChannelID, j.st.PostMessageID, j.st.RemovePending = 0, 0, false
	j.st.ImageHash = ""
	j.mem.fingerprint = ""
}

// removePost takes the post down (FR-40, FR-41). If that may work later, the
// post stays marked and an error is returned.
func (j *job) removePost(ctx context.Context) error {
	if !j.st.RemovePending {
		j.st.RemovePending = true
		if err := j.save(ctx); err != nil {
			return err
		}
	}
	result, err := j.opts.Publisher.Remove(ctx, domain.PostRef{ChannelID: j.st.PostChannelID, MessageID: j.st.PostMessageID})
	switch {
	case err == nil:
		j.log.InfoContext(ctx, "post removed", logging.Event("post_removed"), logging.Profile(j.p.ID), "result", string(result))
	case errors.Is(err, domain.ErrPostNotFound):
		j.log.InfoContext(ctx, "post was already gone", logging.Event("post_gone"), logging.Profile(j.p.ID))
	case errors.Is(err, domain.ErrNoRights) && j.p.Tracked() && j.st.PostChannelID == j.p.TelegramChannelID:
		j.setRights(ctx, false)
		j.failed(ctx, "post_remove_failed", err)
		return err
	case errors.Is(err, domain.ErrNoRights), errors.Is(err, domain.ErrRejected):
		// It will never work: the channel is not ours any more or Telegram refuses.
		j.abandoned = true
		j.failed(ctx, "post_remove_failed", err)
	default:
		j.failed(ctx, "post_remove_failed", err)
		return err
	}
	j.dropPost()
	return j.save(ctx)
}

// setRights saves a change of the bot's rights and tells about it once (FR-43).
func (j *job) setRights(ctx context.Context, ok bool) {
	changed, err := j.opts.Profiles.SetChannelOK(ctx, j.p.ID, ok)
	if err != nil {
		j.log.ErrorContext(ctx, "rights were not saved", logging.Event("rights_not_saved"), logging.Profile(j.p.ID), logging.Err(err))
		return
	}
	j.p.ChannelOK = ok
	j.mem.rightsChecked = j.opts.Now()
	if !changed {
		return
	}
	event, notice := "rights_lost", domain.NoticeRightsLost
	if ok {
		event, notice = "rights_restored", domain.NoticeRightsRestored
	}
	j.log.InfoContext(ctx, "rights in the channel changed", logging.Event(event), logging.Profile(j.p.ID))
	j.notify(ctx, notice)
}

// checkRights looks for returned rights from time to time: the bot may have
// been offline when Telegram reported the change.
func (j *job) checkRights(ctx context.Context) {
	if j.p.ChannelOK || j.opts.Now().Before(j.mem.rightsChecked.Add(j.opts.UpdateInterval)) {
		return
	}
	j.mem.rightsChecked = j.opts.Now()
	member, err := j.opts.Rights.BotMember(ctx, j.p.TelegramChannelID)
	if err == nil && member.CanPublish() {
		j.setRights(ctx, true)
	}
}

// loadGoal updates the progress text. The caller saves the state.
func (j *job) loadGoal(ctx context.Context, timeout time.Duration) {
	if !j.p.GoalEnabled || j.p.DonateURL == "" {
		j.st.GoalText, j.st.GoalFailures = "", 0
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	goal, err := j.opts.Goals.ActiveGoal(ctx, j.p.ID)
	switch {
	case err == nil:
		j.st.GoalText, j.st.GoalFailures = j.opts.FormatGoal(goal), 0
	case errors.Is(err, domain.ErrNoGoal), errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrReconnectRequired):
		j.st.GoalText, j.st.GoalFailures = "", 0
	default: // keep the last value for a while (FR-39)
		j.log.WarnContext(ctx, "goal is unavailable", logging.Event("goal_failed"), logging.Profile(j.p.ID), logging.Err(err))
		if j.st.GoalFailures++; j.st.GoalFailures >= maxGoalFailures {
			j.st.GoalText = ""
		}
	}
}

func (j *job) render() (domain.Post, error) {
	post, err := j.opts.Publisher.Render(domain.PostData{
		Template: j.p.PostTemplate, ChannelLogin: j.p.TwitchLogin, ChannelName: j.mem.stream.UserName,
		Title: j.st.Title, Game: j.st.Game, DonateURL: j.p.DonateURL, DonateText: j.st.GoalText,
	})
	if err != nil {
		return domain.Post{}, fmt.Errorf("render post: %w", err)
	}
	return post, nil
}

// image chooses the picture (FR-29) and its key, which tells whether the
// picture of the post has changed.
func (j *job) image(ctx context.Context) (domain.Image, string) {
	if isPreview(j.st.ImageHash) && j.opts.Now().Before(j.mem.imageAt.Add(previewCache)) {
		return domain.Image{}, j.st.ImageHash // Twitch would return the same one
	}
	data, err := j.opts.Streams.Preview(ctx, j.mem.stream.ThumbnailURL)
	if err == nil {
		return domain.Image{JPEG: data}, hash("preview", data)
	}
	if !errors.Is(err, domain.ErrPreviewNotReady) {
		j.log.WarnContext(ctx, "preview is unavailable", logging.Event("preview_failed"), logging.Profile(j.p.ID), logging.Err(err))
	}
	if isPreview(j.st.ImageHash) {
		return domain.Image{}, j.st.ImageHash // an older screenshot is better than a still picture
	}
	if id := j.p.CustomImageFileID; id != "" {
		return domain.Image{FileID: id}, hash("file", []byte(id))
	}
	return domain.Image{}, placeholderKey
}

func hash(kind string, data []byte) string {
	sum := sha256.Sum256(data)
	return kind + ":" + hex.EncodeToString(sum[:])
}

func isPreview(key string) bool { return len(key) > 8 && key[:8] == "preview:" }

func fingerprint(post domain.Post) string {
	data, _ := json.Marshal(post) // plain strings always marshal
	return hash("post", data)
}
