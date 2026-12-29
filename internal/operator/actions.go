package operator

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strconv"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

// Actions of the operator's journal (FR-52).
const (
	actionBlock             = "block"
	actionUnblock           = "unblock"
	actionBroadcast         = "broadcast"
	actionOpenRegistration  = "open_registration"
	actionCloseRegistration = "close_registration"
)

func (p *Panel) status(ctx context.Context, profile domain.Profile) (domain.ProfileStatus, error) {
	st, err := p.opts.States.StreamState(ctx, profile.ID)
	return domain.ProfileStatus{Profile: profile, State: st}, err
}

// journal must not hide the result of an action that is already done.
func (p *Panel) journal(ctx context.Context, action string, profileID int64, details string) {
	p.log.InfoContext(ctx, "operator action", logging.Event("operator_action"), logging.Profile(profileID), "action", action)
	err := p.opts.Store.LogOperatorAction(ctx, domain.OperatorAction{Action: action, ProfileID: profileID, Details: details})
	if err != nil {
		p.log.ErrorContext(ctx, "operator action was not recorded", logging.Event("operator_log_failed"), logging.Err(err))
	}
}

// done records an action with a post and returns to the card.
func (p *Panel) done(ctx context.Context, profile domain.Profile, action, note string, err error, record bool) (screen, error) {
	details := ""
	if err != nil {
		details = "failed"
		note = "⚠️ Telegram не выполнил запрос. Бот попробует ещё раз сам."
		p.log.WarnContext(ctx, "post was not changed", logging.Event("post_not_changed"), logging.Profile(profile.ID), logging.Err(err))
	}
	if record {
		p.journal(ctx, action, profile.ID, details)
	}
	return p.reload(ctx, profile.ID, note)
}

func (p *Panel) reload(ctx context.Context, id int64, note string) (screen, error) {
	profile, err := p.opts.Profiles.Profile(ctx, id)
	if err != nil {
		return screen{}, err
	}
	return p.card(ctx, profile, note)
}

func (p *Panel) refreshPost(ctx context.Context, profile domain.Profile) (screen, error) {
	return p.done(ctx, profile, "", "🔄 Пост обновлён.", p.opts.Posts.Refresh(ctx, profile.ID), false)
}

// block changes only the operator's flag, so unblocking returns the settings (FR-48).
func (p *Panel) block(ctx context.Context, profile domain.Profile, blocked bool) (screen, error) {
	if profile.Blocked == blocked {
		return p.card(ctx, profile, "")
	}
	saved := false
	err := p.opts.Posts.Change(ctx, profile.ID, func(ctx context.Context) error {
		err := p.opts.Profiles.SetBlocked(ctx, profile.ID, blocked)
		saved = err == nil
		return err
	})
	if err != nil && !saved {
		return screen{}, err
	}
	action, note, notice := actionUnblock, "✅ Профиль разблокирован.", domain.NoticeUnblocked
	if blocked {
		action, note, notice = actionBlock, "⛔ Профиль заблокирован.", domain.NoticeBlocked
	}
	if err != nil {
		note += " Пост пока не убран, бот попробует ещё раз сам."
	}
	p.journal(ctx, action, profile.ID, "")
	if err := p.opts.Notifier.Notify(ctx, profile.ID, notice); err != nil {
		note += " Сообщить владельцу не удалось."
		p.log.WarnContext(ctx, "owner was not notified", logging.Event("notice_failed"), logging.Profile(profile.ID), logging.Err(err))
	}
	return p.reload(ctx, profile.ID, note)
}

// registration asks before closing or opening (FR-51, FR-52).
func (p *Panel) registration(ctx context.Context, answer string) (screen, error) {
	switch answer {
	case "":
		closed, err := p.opts.Store.AppState(ctx, domain.StateRegistrationClosed)
		if err != nil {
			return screen{}, err
		}
		if closed != "" {
			return confirm("🚪 Открыть регистрацию новых профилей?", "Да, открыть", "reg:open", "home"), nil
		}
		return confirm("🚪 Закрыть регистрацию? Действующие профили продолжат работать.", "Да, закрыть", "reg:close", "home"), nil
	case "open", "close":
		value, action := "", actionOpenRegistration
		if answer == "close" {
			value, action = "1", actionCloseRegistration
		}
		if err := p.opts.Store.SetAppState(ctx, domain.StateRegistrationClosed, value); err != nil {
			return screen{}, err
		}
		p.journal(ctx, action, 0, "")
		return p.home(ctx)
	}
	return screen{}, domain.ErrForbidden
}

func (p *Panel) backup(ctx context.Context) (screen, error) {
	if err := p.opts.Backup.Backup(ctx); err != nil {
		p.log.ErrorContext(ctx, "backup failed", logging.Event("backup_failed"), logging.Err(err))
		return screen{alert: "Копию сделать не удалось. Подробности в логах."}, nil
	}
	p.log.InfoContext(ctx, "backup created", logging.Event("backup_created"))
	s, err := p.home(ctx)
	s.html = "💾 Копия готова.\n\n" + s.html
	return s, err
}

func (p *Panel) notifications(ctx context.Context, answer string) (screen, error) {
	off, err := p.opts.Store.AppState(ctx, domain.StateNotifyNewProfileOff)
	if err != nil {
		return screen{}, err
	}
	switch answer {
	case "":
	case "on", "off":
		off = ""
		if answer == "off" {
			off = "1"
		}
		if err := p.opts.Store.SetAppState(ctx, domain.StateNotifyNewProfileOff, off); err != nil {
			return screen{}, err
		}
	default:
		return screen{}, domain.ErrForbidden
	}
	toggle := button("Новые профили: вкл", "ntf:off")
	if off != "" {
		toggle = button("Новые профили: выкл", "ntf:on")
	}
	return screen{html: "🔔 <b>Уведомления</b>\n\nВсегда приходят: сбои Twitch, Telegram и Donatty дольше 10 минут, ошибки копирования, мало места на диске, мало свободных подключений Donatty.\n\nМожно выключить сообщения о новых профилях.",
		kb: domain.Keyboard{toggle, button(buttonBack, "home")}}, nil
}

// sendDraft sends the confirmed text once.
func (p *Panel) sendDraft(ctx context.Context, draftID string) (screen, error) {
	p.mu.Lock()
	text, id := p.session.draft, p.session.draftFor
	if strconv.FormatInt(p.session.draftID, 10) != draftID {
		text, id = "", 0
	}
	busy := text != "" && id == 0 && p.session.sending
	if !busy && text != "" {
		p.session.draft = ""
		p.session.sending = p.session.sending || id == 0
	}
	p.mu.Unlock()
	switch {
	case busy:
		return screen{alert: "Предыдущая рассылка ещё идёт."}, nil
	case text == "":
		return screen{alert: "Текст уже отправлен или потерян при перезапуске."}, nil
	case id != 0:
		return p.messageOwner(ctx, id, text)
	}
	owners, err := p.opts.Members.ReachableOwners(ctx)
	if err != nil {
		p.finishSending()
		return screen{}, err
	}
	p.journal(ctx, actionBroadcast, 0, fmt.Sprintf("recipients: %d", len(owners)))
	p.background.Go(func() {
		defer p.finishSending()
		p.broadcast(p.life, owners, text)
	})
	return screen{html: fmt.Sprintf("📣 Рассылка началась, получателей: %d. Бот напишет, когда закончит.", len(owners)), kb: domain.Keyboard{button(buttonBack, "home")}}, nil
}

func (p *Panel) finishSending() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.session.sending = false
}

func operatorMessage(text string) domain.Message {
	return domain.Message{HTML: "📣 <b>Сообщение от оператора бота</b>\n\n" + html.EscapeString(text)}
}

// deliver sends a message to a user and remembers those who blocked the bot.
func (p *Panel) deliver(ctx context.Context, userID int64, msg domain.Message) error {
	_, err := p.opts.Messenger.Send(ctx, userID, msg)
	if errors.Is(err, domain.ErrUserUnreachable) {
		if err := p.opts.Members.SetReachable(ctx, userID, false); err != nil && !errors.Is(err, domain.ErrNotFound) {
			p.log.WarnContext(ctx, "user was not updated", logging.Event("user_update_failed"), logging.Err(err))
		}
	}
	return err
}

func (p *Panel) broadcast(ctx context.Context, owners []int64, text string) {
	delivered := 0
	for _, id := range owners {
		if ctx.Err() != nil {
			break // the bot is stopping
		}
		if p.deliver(ctx, id, operatorMessage(text)) == nil {
			delivered++
		}
	}
	p.log.InfoContext(ctx, "broadcast finished", logging.Event("broadcast_finished"), "delivered", delivered, "recipients", len(owners))
	p.tell(context.WithoutCancel(ctx), fmt.Sprintf("📣 Рассылка закончена: доставлено %d из %d.", delivered, len(owners)))
}

func (p *Panel) messageOwner(ctx context.Context, id int64, text string) (screen, error) {
	members, err := p.opts.Members.Members(ctx, id)
	if err != nil {
		return screen{}, err
	}
	note := "⚠️ Владелец заблокировал бота, сообщение не доставлено."
	for _, m := range members {
		if m.Role != domain.RoleOwner || !m.Reachable {
			continue
		}
		switch err := p.deliver(ctx, m.TelegramID, operatorMessage(text)); {
		case err == nil:
			note = "✉️ Сообщение отправлено."
		case errors.Is(err, domain.ErrUserUnreachable):
		default:
			note = "⚠️ Telegram не подтвердил отправку."
			p.log.WarnContext(ctx, "message to the owner failed", logging.Event("message_failed"), logging.Profile(id), logging.Err(err))
		}
	}
	return p.reload(ctx, id, note)
}

// tell writes to the operator.
func (p *Panel) tell(ctx context.Context, text string) bool {
	if p.opts.OperatorID == 0 {
		return true
	}
	_, err := p.opts.Messenger.Send(ctx, p.opts.OperatorID, domain.Message{HTML: text, Keyboard: domain.Keyboard{button("🛠 Открыть панель", "home")}})
	if err != nil {
		p.log.WarnContext(ctx, "operator was not notified", logging.Event("operator_notice_failed"), logging.Err(err))
	}
	return err == nil
}

// ProfileCreated implements domain.NewProfileListener (FR-53).
func (p *Panel) ProfileCreated(ctx context.Context, profileID int64) {
	off, err := p.opts.Store.AppState(ctx, domain.StateNotifyNewProfileOff)
	if err != nil || off != "" {
		return
	}
	p.tell(ctx, fmt.Sprintf("🆕 Новый профиль №%d.", profileID))
}
