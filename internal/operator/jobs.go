package operator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const (
	jobInterval  = time.Minute
	slowInterval = time.Hour
	backupHour   = 4
	minFreeBytes = 1 << 30

	draftLife    = 180 * 24 * time.Hour
	draftWarning = 3 * 24 * time.Hour
	errorsLife   = 7 * 24 * time.Hour

	donattyAlertPercent = 80
)

// DonattyJobs are the periodic duties of the donatty component.
type DonattyJobs interface {
	Recover(ctx context.Context) error
	RefreshStale(ctx context.Context) error
	Disconnect(ctx context.Context, profileID int64) error
}

// JobOptions configures maintenance.
type JobOptions struct {
	Donatty DonattyJobs
	Logins  domain.LoginStore
	// FreeSpace returns free bytes on the disk with the database.
	FreeSpace func() (uint64, error)
}

// Jobs runs maintenance and sends alerts (FR-53).
type Jobs struct {
	*Panel
	jobs     JobOptions
	slowNext time.Time
	// Every alert is sent once until the problem is gone.
	diskAlert, limitAlert, backupAlert bool
	backupRetry                        time.Time
}

// NewJobs creates maintenance on top of a panel.
func NewJobs(panel *Panel, opts JobOptions) *Jobs { return &Jobs{Panel: panel, jobs: opts} }

// Run works until ctx is cancelled.
func (j *Jobs) Run(ctx context.Context) error {
	t := time.NewTicker(jobInterval)
	defer t.Stop()
	for {
		j.tick(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (j *Jobs) tick(ctx context.Context) {
	now := j.opts.Now()
	j.reportHealth(ctx)
	j.dailyBackup(ctx, now)
	j.check(ctx, "recover_donatty", j.jobs.Donatty.Recover(ctx))
	if now.Before(j.slowNext) {
		return
	}
	j.slowNext = now.Add(slowInterval)
	j.checkDisk(ctx)
	j.checkDonattyLimit(ctx)
	j.check(ctx, "refresh_donatty", j.jobs.Donatty.RefreshStale(ctx))
	j.check(ctx, "delete_logins", j.jobs.Logins.DeleteExpiredLogins(ctx))
	j.check(ctx, "delete_errors", j.opts.Store.DeleteOldErrors(ctx, now.Add(-errorsLife)))
	j.check(ctx, "drafts", j.drafts(ctx, now))
}

func (j *Jobs) check(ctx context.Context, job string, err error) {
	if err != nil && ctx.Err() == nil {
		j.log.WarnContext(ctx, "maintenance failed", logging.Event("job_failed"), slog.String("job", job), logging.Err(err))
	}
}

var serviceNames = map[domain.Service]string{domain.ServiceTwitch: "Twitch", domain.ServiceTelegram: "Telegram", domain.ServiceDonatty: "Donatty"}

func (j *Jobs) reportHealth(ctx context.Context) {
	for _, c := range j.opts.Health.changes() {
		text := fmt.Sprintf("❌ %s недоступен уже %d мин.", serviceNames[c.service], int(c.down.Minutes()))
		event := "service_down"
		if c.up {
			text = fmt.Sprintf("✅ %s снова работает. Был недоступен %d мин.", serviceNames[c.service], int(c.down.Minutes()))
			event = "service_up"
		}
		j.log.WarnContext(ctx, "service availability changed", logging.Event(event), slog.String("service", string(c.service)))
		if j.tell(ctx, text) {
			j.opts.Health.told(c)
		}
	}
}

// dailyBackup makes a copy at 04:00, or later if the bot was off then.
func (j *Jobs) dailyBackup(ctx context.Context, now time.Time) {
	if now.Before(j.backupRetry) {
		return
	}
	local := now.In(j.opts.Timezone)
	due := time.Date(local.Year(), local.Month(), local.Day(), backupHour, 0, 0, 0, j.opts.Timezone)
	if due.After(now) {
		due = due.AddDate(0, 0, -1)
	}
	last, err := j.lastBackup(ctx)
	if err == nil && !last.Before(due) {
		return
	}
	if err = j.opts.Backup.Backup(ctx); err != nil {
		if ctx.Err() != nil {
			return
		}
		j.backupRetry = now.Add(slowInterval)
		j.log.ErrorContext(ctx, "backup failed", logging.Event("backup_failed"), logging.Err(err))
		if !j.backupAlert {
			j.backupAlert = j.tell(ctx, "❌ Не удалось сделать резервную копию БД. Бот будет пробовать раз в час.")
		}
		return
	}
	j.backupAlert = false
	j.log.InfoContext(ctx, "backup created", logging.Event("backup_created"))
}

func (j *Jobs) checkDisk(ctx context.Context) {
	free, err := j.jobs.FreeSpace()
	if err != nil {
		j.check(ctx, "free_space", err)
		return
	}
	if free >= minFreeBytes {
		j.diskAlert = false
	} else if !j.diskAlert {
		j.diskAlert = j.tell(ctx, fmt.Sprintf("⚠️ На диске осталось %d МБ.", free>>20))
	}
}

func (j *Jobs) checkDonattyLimit(ctx context.Context) {
	limit := j.opts.DonattyLimit
	if limit <= 0 {
		return
	}
	used, err := j.opts.Connections.CountDonattyConnections(ctx)
	if err != nil {
		j.check(ctx, "donatty_limit", err)
		return
	}
	if used*100 < limit*donattyAlertPercent {
		j.limitAlert = false
	} else if !j.limitAlert {
		j.limitAlert = j.tell(ctx, fmt.Sprintf("⚠️ Занято подключений Donatty: %d из %d. Запросите проверку приложения в поддержке Donatty.", used, limit))
	}
}

// drafts warns about abandoned profiles and deletes them later (FR-5).
func (j *Jobs) drafts(ctx context.Context, now time.Time) error {
	var failed []error
	warn, err := j.opts.Profiles.DraftsToWarn(ctx, now.Add(draftWarning-draftLife))
	failed = append(failed, err)
	for _, id := range warn {
		if err := j.opts.Notifier.Notify(ctx, id, domain.NoticeDraftExpiring); err != nil {
			failed = append(failed, err)
			continue // not deleted without a warning
		}
		failed = append(failed, j.opts.Profiles.MarkDraftWarned(ctx, id))
	}
	untouched, warned := now.Add(-draftLife), now.Add(-draftWarning)
	expired, err := j.opts.Profiles.ExpiredDrafts(ctx, untouched, warned)
	failed = append(failed, err)
	for _, id := range expired {
		_, err := j.opts.Posts.Delete(ctx, id, func(ctx context.Context) error {
			// Access to Donatty is revoked first: the tokens go with the profile.
			if err := j.jobs.Donatty.Disconnect(ctx, id); err != nil && !errors.Is(err, domain.ErrNotFound) {
				j.check(ctx, "revoke_donatty", err)
			}
			deleted, err := j.opts.Profiles.DeleteExpiredDraft(ctx, id, untouched, warned)
			if deleted {
				j.log.InfoContext(ctx, "draft deleted", logging.Event("draft_deleted"), logging.Profile(id))
			}
			return err
		})
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}
