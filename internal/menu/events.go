package menu

import (
	"context"
	"errors"
	"fmt"
	"html"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

// tell sends a message to a user. People who blocked the bot are remembered and
// are not written to until the next /start (6.2).
func (m *Menu) tell(ctx context.Context, userID int64, msg domain.Message) error {
	u, err := m.opts.Members.User(ctx, userID)
	if errors.Is(err, domain.ErrNotFound) || err == nil && !u.Reachable {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = m.opts.Messenger.Send(ctx, userID, msg)
	if errors.Is(err, domain.ErrUserUnreachable) {
		if err := m.opts.Members.SetReachable(ctx, userID, false); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		return nil
	}
	return err
}

// report shows the result of a sign-in as a new message with the next step.
// The setting is already saved, so a failure is only logged.
func (m *Menu) report(ctx context.Context, login domain.Login, note string, kb domain.Keyboard) {
	msg := domain.Message{HTML: note, Keyboard: kb}
	if kb == nil {
		msg.Keyboard = domain.Keyboard{{{Text: "Продолжить", Data: data("wiz", login.ProfileID)}}}
	}
	if err := m.tell(ctx, login.TelegramID, msg); err != nil {
		m.log.WarnContext(ctx, "sign-in result was not delivered", logging.Event("message_failed"), logging.Profile(login.ProfileID), logging.Err(err))
	}
}

// TwitchConnected implements domain.LoginEvents. The exchange takes time, so the
// role is checked once more.
func (m *Menu) TwitchConnected(ctx context.Context, login domain.Login, user domain.TwitchUser) error {
	t, err := m.access(ctx, login.TelegramID, login.ProfileID, true)
	if err != nil {
		return fmt.Errorf("connect twitch: %w", err)
	}
	save := func(ctx context.Context) error { return m.opts.Profiles.SetTwitch(ctx, t.p.ID, user) }
	note := fmt.Sprintf("✅ Twitch подключён: <b>%s</b>.", html.EscapeString(user.Login))
	if t.p.TwitchUserID != "" && t.p.TwitchUserID != user.ID {
		note, err = m.change(ctx, t.p.ID, note, save)
	} else if err = save(ctx); err == nil {
		note = m.refresh(ctx, t.p.ID, note)
	}
	if err != nil {
		return fmt.Errorf("connect twitch: %w", err)
	}
	if err := m.advance(ctx, t.p, domain.StepTwitch, domain.StepChannel); err != nil {
		return fmt.Errorf("connect twitch: %w", err)
	}
	m.log.InfoContext(ctx, "twitch connected", logging.Event("twitch_connected"), logging.Profile(t.p.ID))
	m.report(ctx, login, note, nil)
	return nil
}

// DonattyConnected implements domain.LoginEvents.
func (m *Menu) DonattyConnected(ctx context.Context, login domain.Login, account domain.DonattyAccount) error {
	t, err := m.access(ctx, login.TelegramID, login.ProfileID, true)
	if err != nil {
		if errors.Is(err, domain.ErrForbidden) {
			// The owner changed during the sign-in: do not keep the access.
			if err := m.opts.Donatty.Disconnect(ctx, login.ProfileID); err != nil && !errors.Is(err, domain.ErrNotFound) {
				m.log.WarnContext(ctx, "donatty was not revoked", logging.Event("donatty_not_revoked"), logging.Profile(login.ProfileID), logging.Err(err))
			}
		}
		return fmt.Errorf("connect donatty: %w", err)
	}
	note := fmt.Sprintf("✅ Donatty подключён: <b>%s</b>.", html.EscapeString(account.DisplayName))
	page := account.DonatePageURL
	ask := page != "" && t.p.DonateURL != "" && t.p.DonateURLManual && t.p.DonateURL != page
	if page != "" && !ask && t.p.DonateURL != page {
		if err := m.opts.Profiles.SetDonateURL(ctx, t.p.ID, page, false); err != nil {
			return fmt.Errorf("connect donatty: %w", err)
		}
	}
	if err := m.advance(ctx, t.p, domain.StepDonation, domain.StepPreview); err != nil {
		return fmt.Errorf("connect donatty: %w", err)
	}
	note = m.refresh(ctx, t.p.ID, note)
	if !ask {
		if page == "" && t.p.DonateURL == "" {
			note += "\nАдрес страницы доната Donatty не передал, укажите его вручную в настройках."
		}
		m.report(ctx, login, note, nil)
		return nil
	}
	note += "\n\nВ профиле уже есть ссылка на донат, заданная вручную:\n" + html.EscapeString(t.p.DonateURL) +
		"\n\nЗаменить её на страницу Donatty?\n" + html.EscapeString(page)
	m.report(ctx, login, note, domain.Keyboard{
		{{Text: "Заменить", Data: data("linkrepl", t.p.ID)}}, {{Text: "Оставить прежнюю", Data: data("wiz", t.p.ID)}},
	})
	return nil
}

// LoginFailed implements domain.LoginEvents.
func (m *Menu) LoginFailed(ctx context.Context, login domain.Login, reason domain.LoginFailure) {
	name, again := "Twitch", "tw"
	if login.Provider == domain.ProviderDonatty {
		name, again = "Donatty", "don"
	}
	text := name + " не подтвердил вход. Попробуйте ещё раз."
	switch reason {
	case domain.LoginDenied:
		text = "Доступ не разрешён: вход отменён на сайте " + name + "."
		if login.Provider == domain.ProviderDonatty {
			text += " Donatty отказывает и тогда, когда достигнут лимит подключений."
		}
	case domain.LoginLimit:
		text = "Достигнут лимит подключений " + name + ". Попробуйте позже."
	case domain.LoginAccountUsed:
		text = "Этот аккаунт " + name + " уже подключён к другому профилю. Отключите его там и войдите ещё раз."
	case domain.LoginUnavailable:
		text = name + " временно недоступен. Попробуйте через несколько минут."
	}
	kb := domain.Keyboard{{{Text: "🔄 Повторить", Data: data(again, login.ProfileID)}}}
	if login.Provider == domain.ProviderDonatty {
		kb = append(kb, []domain.Button{{Text: "🔗 Указать ссылку вручную", Data: data("link", login.ProfileID)}})
	}
	m.report(ctx, login, "❌ "+text, append(kb, []domain.Button{{Text: "Открыть меню", Data: data("wiz", login.ProfileID)}}))
}

type noticeText struct {
	html string
	// button and action are optional.
	button, action string
	// everyone means administrators get the notice too.
	everyone bool
}

var noticeTexts = map[domain.Notice]noticeText{
	domain.NoticeDonattyLost: {html: "⚠️ Доступ к Donatty пропал, прогресс цели в постах не показывается. Кнопка доната работает как обычно.",
		button: "💰 Переподключить", action: "don"},
	domain.NoticePossibleDuplicate: {html: "⚠️ Telegram не подтвердил первую публикацию, и бот отправил пост ещё раз. Проверьте канал: там может быть лишний пост, удалите его вручную."},
	domain.NoticePublishStopped: {html: "⚠️ Telegram дважды не подтвердил публикацию поста. Проверьте канал: пост мог появиться, но обновлять и удалять его бот не сможет.\n\nЕсли поста нет, опубликуйте ещё раз.",
		button: "🔁 Опубликовать ещё раз", action: "again"},
	domain.NoticeOutcomeUnknown: {html: "⚠️ Стрим закончился, а Telegram так и не подтвердил публикацию поста. Проверьте канал: если пост остался, удалите его вручную."},
	domain.NoticeRightsLost: {html: "⚠️ У бота больше нет прав в Telegram-канале, посты приостановлены. Верните боту права публиковать, изменять и удалять сообщения.",
		button: "🔄 Проверить права", action: "chk", everyone: true},
	domain.NoticeRightsRestored: {html: "✅ Права в Telegram-канале вернулись, бот продолжает работу.", everyone: true},
	domain.NoticeDraftExpiring: {html: "⌛ Настройка профиля не закончена, и он давно не менялся. Через 3 дня бот удалит его. Чтобы сохранить профиль, продолжите настройку.",
		button: "▶️ Продолжить настройку", action: "wiz", everyone: true},
	domain.NoticeBlocked:   {html: "⛔ Оператор заблокировал профиль. Посты не публикуются, настройки сохранены."},
	domain.NoticeUnblocked: {html: "✅ Оператор разблокировал профиль, прежние настройки снова действуют."},
}

// Notify implements domain.ProfileNotifier.
func (m *Menu) Notify(ctx context.Context, profileID int64, notice domain.Notice) error {
	text, ok := noticeTexts[notice]
	if !ok {
		return fmt.Errorf("notify: unknown notice %q", notice)
	}
	p, err := m.opts.Profiles.Profile(ctx, profileID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil // nobody to tell
	}
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	members, err := m.opts.Members.Members(ctx, profileID)
	if err != nil {
		return fmt.Errorf("notify: %w", err)
	}
	msg := domain.Message{HTML: "<b>" + profileTitle(p) + "</b>\n" + text.html}
	if text.button != "" {
		msg.Keyboard = append(msg.Keyboard, []domain.Button{{Text: text.button, Data: data(text.action, profileID)}})
	}
	msg.Keyboard = append(msg.Keyboard, []domain.Button{{Text: "Открыть меню", Data: data("home", profileID)}})
	delivered := false
	var failed []error
	for _, member := range members {
		if member.Role != domain.RoleOwner && !text.everyone {
			continue
		}
		if err := m.tell(ctx, member.TelegramID, msg); err != nil {
			failed = append(failed, err)
		} else {
			delivered = true
		}
	}
	if !delivered && len(failed) > 0 {
		return fmt.Errorf("notify: %w", errors.Join(failed...))
	}
	if len(failed) > 0 {
		m.log.WarnContext(ctx, "notice was not delivered to everyone", logging.Event("message_failed"), logging.Profile(profileID), logging.Err(errors.Join(failed...)))
	}
	return nil
}
