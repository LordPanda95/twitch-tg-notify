package menu

import (
	"context"
	"errors"
	"fmt"
	"html"

	"github.com/go-telegram/bot/models"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

// target is a profile with the role of the current user, read from the
// database for this very action.
type target struct {
	p    domain.Profile
	role domain.Role
}

func (t target) owner() bool { return t.role == domain.RoleOwner }

type handler func(m *Menu, ctx context.Context, v *visit, t target, arg int64) (screen, error)

type action struct {
	// ownerOnly closes the action for administrators (FR-2).
	ownerOnly bool
	run       handler
}

// actions lists every button that works with a profile.
var actions map[string]action

func init() {
	actions = map[string]action{
		"home": {run: (*Menu).home},
		"wiz": {run: func(m *Menu, ctx context.Context, v *visit, t target, _ int64) (screen, error) {
			return m.entry(ctx, v, t)
		}},
		"set":      {run: (*Menu).settingsScreen},
		"on":       {run: (*Menu).enable},
		"off":      {run: (*Menu).disable},
		"pv":       {run: (*Menu).preview},
		"chk":      {run: (*Menu).checkRights},
		"goal":     {run: (*Menu).toggleGoal},
		"text":     {run: (*Menu).templateScreen},
		"textdef":  {run: (*Menu).resetTemplate},
		"img":      {run: (*Menu).imageScreen},
		"imgdef":   {run: (*Menu).resetImage},
		"skip":     {ownerOnly: true, run: (*Menu).skipDonation},
		"tw":       {ownerOnly: true, run: (*Menu).twitchScreen},
		"ch":       {ownerOnly: true, run: (*Menu).channelScreen},
		"don":      {ownerOnly: true, run: (*Menu).donattyScreen},
		"donoff":   {ownerOnly: true, run: (*Menu).confirmDisconnect},
		"donoffy":  {ownerOnly: true, run: (*Menu).disconnectDonatty},
		"link":     {ownerOnly: true, run: (*Menu).donateURLScreen},
		"linkdel":  {ownerOnly: true, run: (*Menu).deleteDonateURL},
		"linkrepl": {ownerOnly: true, run: (*Menu).replaceDonateURL},
		"again":    {ownerOnly: true, run: (*Menu).publishAgain},
		"adm":      {ownerOnly: true, run: (*Menu).adminsScreen},
		"inv":      {ownerOnly: true, run: (*Menu).invite},
		"rm":       {ownerOnly: true, run: (*Menu).confirmRemove},
		"rmy":      {ownerOnly: true, run: (*Menu).removeAdmin},
		"own":      {ownerOnly: true, run: (*Menu).confirmTransfer},
		"owny":     {ownerOnly: true, run: (*Menu).transfer},
		"del":      {ownerOnly: true, run: (*Menu).confirmDelete},
		"dely":     {ownerOnly: true, run: (*Menu).deleteProfile},
	}
}

// press runs the action of a button.
func (m *Menu) press(ctx context.Context, v *visit, raw string) (screen, error) {
	cmd, ok := parseData(raw)
	if !ok {
		return screen{}, domain.ErrForbidden
	}
	switch cmd.action {
	case "list":
		list, err := m.opts.Profiles.UserProfiles(ctx, v.userID)
		if err != nil {
			return screen{}, err
		}
		return m.listScreen(v, list), nil
	case "new":
		return m.createProfile(ctx, v)
	case "help": // the profile only tells where the back button leads
		return m.help(v, cmd.arg, cmd.profileID), nil
	}
	a, ok := actions[cmd.action]
	if !ok {
		return screen{}, domain.ErrForbidden
	}
	t, err := m.access(ctx, v.userID, cmd.profileID, a.ownerOnly)
	if err != nil {
		return screen{}, err
	}
	v.profileID = t.p.ID
	return a.run(m, ctx, v, t, cmd.arg)
}

// access checks the role of a user in a profile (FR-3). A foreign profile and a
// missing one are not distinguished.
func (m *Menu) access(ctx context.Context, userID, profileID int64, ownerOnly bool) (target, error) {
	role, err := m.opts.Members.Role(ctx, profileID, userID)
	if errors.Is(err, domain.ErrNotFound) || err == nil && role != domain.RoleOwner && (ownerOnly || role != domain.RoleAdmin) {
		m.log.WarnContext(ctx, "action refused", logging.Event("access_denied"), logging.Profile(profileID))
		return target{}, domain.ErrForbidden
	}
	if err != nil {
		return target{}, err
	}
	p, err := m.opts.Profiles.Profile(ctx, profileID)
	if errors.Is(err, domain.ErrNotFound) {
		return target{}, domain.ErrForbidden
	}
	return target{p: p, role: role}, err
}

// reload reads the profile after a change and shows the next screen: the wizard
// or the given one.
func (m *Menu) reload(ctx context.Context, v *visit, t target, next handler) (screen, error) {
	p, err := m.opts.Profiles.Profile(ctx, t.p.ID)
	if err != nil {
		return screen{}, err
	}
	t.p = p
	if p.SetupStep != domain.StepDone {
		return m.entry(ctx, v, t)
	}
	return next(m, ctx, v, t, 0)
}

func (m *Menu) settingsScreen(_ context.Context, _ *visit, t target, _ int64) (screen, error) {
	return settings(t), nil
}

// advance moves the wizard forward if the user is on this step.
func (m *Menu) advance(ctx context.Context, p domain.Profile, from, to domain.SetupStep) error {
	if p.SetupStep != from {
		return nil
	}
	return m.opts.Profiles.SetSetupStep(ctx, p.ID, to)
}

// saved describes a saved setting and separately a failure to update the post (FR-12).
func (m *Menu) saved(ctx context.Context, profileID int64, text string, err error) string {
	if err == nil {
		return text
	}
	m.log.WarnContext(ctx, "post was not changed", logging.Event("post_not_changed"), logging.Profile(profileID), logging.Err(err))
	reason := "Telegram временно недоступен, бот попробует ещё раз сам."
	switch {
	case errors.Is(err, domain.ErrNoRights):
		reason = "у бота нет прав в канале."
	case errors.Is(err, domain.ErrRejected):
		reason = "Telegram не принял пост с этими настройками."
	}
	return text + "\n⚠️ Опубликованный пост изменить не удалось: " + reason
}

func (m *Menu) refresh(ctx context.Context, profileID int64, text string) string {
	return m.saved(ctx, profileID, text, m.opts.Posts.Refresh(ctx, profileID))
}

// change applies a setting that takes the current post down. The setting may be
// saved even if the post stays for now.
func (m *Menu) change(ctx context.Context, profileID int64, text string, mutate func(context.Context) error) (string, error) {
	done := false
	err := m.opts.Posts.Change(ctx, profileID, func(ctx context.Context) error {
		err := mutate(ctx)
		done = err == nil
		return err
	})
	if err != nil && !done {
		return "", err
	}
	return m.saved(ctx, profileID, text, err), nil
}

func (m *Menu) createProfile(ctx context.Context, v *visit) (screen, error) {
	// The record may have been erased together with the last profile.
	if err := m.opts.Members.SaveUser(ctx, v.userID, v.name); err != nil {
		return screen{}, err
	}
	p, err := m.opts.Profiles.CreateProfile(ctx, v.userID, m.opts.Limits)
	if err != nil {
		return screen{}, err
	}
	v.profileID = p.ID
	m.log.InfoContext(ctx, "profile created", logging.Event("profile_created"), logging.Profile(p.ID))
	if m.opts.NewProfiles != nil {
		m.opts.NewProfiles.ProfileCreated(ctx, p.ID)
	}
	return m.entry(ctx, v, target{p: p, role: domain.RoleOwner})
}

func (m *Menu) enable(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	switch {
	case t.p.Blocked:
		v.alert = "Профиль заблокирован оператором."
		return m.home(ctx, v, t, 0)
	case !t.p.Configured():
		v.alert = "Сначала подключите Twitch и Telegram-канал."
		return m.home(ctx, v, t, 0)
	}
	if err := m.opts.Profiles.SetEnabled(ctx, t.p.ID, true); err != nil {
		return screen{}, err
	}
	if t.p.SetupStep != domain.StepDone {
		if err := m.opts.Profiles.SetSetupStep(ctx, t.p.ID, domain.StepDone); err != nil {
			return screen{}, err
		}
	}
	m.log.InfoContext(ctx, "profile enabled", logging.Event("profile_enabled"), logging.Profile(t.p.ID))
	v.note = m.refresh(ctx, t.p.ID, "✅ Бот включён. Пост появится, когда начнётся стрим.")
	return m.reload(ctx, v, t, (*Menu).home)
}

func (m *Menu) disable(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	note, err := m.change(ctx, t.p.ID, "⏸ Бот выключен.", func(ctx context.Context) error {
		return m.opts.Profiles.SetEnabled(ctx, t.p.ID, false)
	})
	if err != nil {
		return screen{}, err
	}
	m.log.InfoContext(ctx, "profile disabled", logging.Event("profile_disabled"), logging.Profile(t.p.ID))
	v.note = note
	return m.reload(ctx, v, t, (*Menu).home)
}

func (m *Menu) publishAgain(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	err := m.opts.Posts.PublishAgain(ctx, t.p.ID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		v.note = "Публиковать нечего: стрим закончился или пост уже есть."
	case err != nil:
		return screen{}, err
	default:
		v.note = "🔄 Пробую опубликовать ещё раз. Это займёт до минуты."
	}
	return m.home(ctx, v, t, 0)
}

func (m *Menu) checkRights(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	if t.p.TelegramChannelID == 0 {
		return m.home(ctx, v, t, 0)
	}
	bot, err := m.opts.Messenger.BotMember(ctx, t.p.TelegramChannelID)
	if err != nil && !errors.Is(err, domain.ErrNoRights) {
		return screen{}, err
	}
	if err := m.opts.Posts.ChannelRightsChanged(ctx, t.p.TelegramChannelID, err == nil && bot.CanPublish()); err != nil {
		return screen{}, err
	}
	if err == nil && bot.CanPublish() {
		v.note = "✅ Права в канале есть."
	} else {
		v.note = textBotRights
	}
	return m.reload(ctx, v, t, (*Menu).home)
}

func (m *Menu) toggleGoal(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	if err := m.opts.Profiles.SetGoalEnabled(ctx, t.p.ID, !t.p.GoalEnabled); err != nil {
		return screen{}, err
	}
	text := "🎯 Прогресс цели включён. Он виден, если подключён Donatty и в нём есть активная цель."
	if t.p.GoalEnabled {
		text = "🎯 Прогресс цели выключен."
	}
	v.note = m.refresh(ctx, t.p.ID, text)
	return m.reload(ctx, v, t, (*Menu).settingsScreen)
}

func (m *Menu) resetTemplate(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	if err := m.opts.Profiles.SetPostTemplate(ctx, t.p.ID, domain.DefaultPostTemplate); err != nil {
		return screen{}, err
	}
	v.note = m.refresh(ctx, t.p.ID, "✅ Вернул исходный текст.")
	return m.reload(ctx, v, t, (*Menu).settingsScreen)
}

func (m *Menu) resetImage(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	if err := m.opts.Profiles.SetCustomImage(ctx, t.p.ID, ""); err != nil {
		return screen{}, err
	}
	v.note = m.refresh(ctx, t.p.ID, "✅ Картинка убрана. Если скриншота стрима не будет, бот поставит стандартную заставку.")
	return m.reload(ctx, v, t, (*Menu).settingsScreen)
}

func (m *Menu) skipDonation(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	if err := m.advance(ctx, t.p, domain.StepDonation, domain.StepPreview); err != nil {
		return screen{}, err
	}
	return m.reload(ctx, v, t, (*Menu).home)
}

// userInput saves a value the bot was waiting for. The role is checked again.
func (m *Menu) userInput(ctx context.Context, v *visit, in input, msg *models.Message) (screen, error) {
	t, err := m.access(ctx, v.userID, in.profileID, in.kind == inputDonateURL)
	if err != nil {
		return screen{}, err
	}
	switch in.kind {
	case inputTemplate:
		return m.saveTemplate(ctx, v, t, msg.Text)
	case inputImage:
		return m.saveImage(ctx, v, t, msg.Photo)
	default:
		return m.saveDonateURL(ctx, v, t, msg.Text)
	}
}

func (m *Menu) saveTemplate(ctx context.Context, v *visit, t target, text string) (screen, error) {
	if err := m.opts.Publisher.ValidateTemplate(text); err != nil {
		v.note = "❌ " + templateProblem(err) + " Прежний текст сохранён."
		return m.templateScreen(ctx, v, t, 0)
	}
	if err := m.opts.Profiles.SetPostTemplate(ctx, t.p.ID, text); err != nil {
		return screen{}, err
	}
	v.note = m.refresh(ctx, t.p.ID, "✅ Текст поста сохранён.")
	return m.reload(ctx, v, t, (*Menu).settingsScreen)
}

func templateProblem(err error) string {
	var te *domain.TemplateError
	if !errors.As(err, &te) {
		return "Не получилось проверить текст."
	}
	detail := "<code>" + html.EscapeString(truncate(te.Detail, 50)) + "</code>"
	switch te.Problem {
	case domain.TemplateEmpty:
		return "Нужен текст, а сообщение пустое."
	case domain.TemplateTooLong:
		return "Текст слишком длинный: подпись к фото в Telegram не больше 1024 символов."
	case domain.TemplateUnknownVariable:
		return "Нет такой переменной: " + detail + "."
	}
	if te.Detail == "" {
		return "Ошибка в разметке: проверьте, что все теги закрыты."
	}
	return "Ошибка в разметке: " + detail + ". Проверьте, что тег поддерживается и закрыт."
}

func (m *Menu) saveImage(ctx context.Context, v *visit, t target, photo []models.PhotoSize) (screen, error) {
	best := models.PhotoSize{}
	for _, size := range photo {
		if size.Width*size.Height > best.Width*best.Height {
			best = size
		}
	}
	if best.FileID == "" {
		v.note = "❌ Это не фото. Отправьте картинку как фото, а не как файл. Прежняя картинка сохранена."
		return m.imageScreen(ctx, v, t, 0)
	}
	if err := m.opts.Profiles.SetCustomImage(ctx, t.p.ID, best.FileID); err != nil {
		return screen{}, err
	}
	v.note = m.refresh(ctx, t.p.ID, "✅ Запасная картинка сохранена. Она появится в посте, если не удастся получить скриншот стрима.")
	return m.reload(ctx, v, t, (*Menu).settingsScreen)
}

func (m *Menu) saveDonateURL(ctx context.Context, v *visit, t target, text string) (screen, error) {
	if !validDonateURL(text) {
		v.note = "❌ Ссылка не подходит. Нужен полный адрес страницы, который начинается с <code>https://</code>. Прежнее значение сохранено."
		return m.donateURLScreen(ctx, v, t, 0)
	}
	if err := m.opts.Profiles.SetDonateURL(ctx, t.p.ID, text, true); err != nil {
		return screen{}, err
	}
	if err := m.advance(ctx, t.p, domain.StepDonation, domain.StepPreview); err != nil {
		return screen{}, err
	}
	v.note = m.refresh(ctx, t.p.ID, "✅ Ссылка на донат сохранена.")
	return m.reload(ctx, v, t, (*Menu).settingsScreen)
}

func (m *Menu) deleteDonateURL(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	if err := m.opts.Profiles.SetDonateURL(ctx, t.p.ID, "", false); err != nil {
		return screen{}, err
	}
	v.note = m.refresh(ctx, t.p.ID, "✅ Ссылка удалена, кнопки доната в посте не будет.")
	return m.reload(ctx, v, t, (*Menu).settingsScreen)
}

// replaceDonateURL answers the question of FR-18.
func (m *Menu) replaceDonateURL(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	conn, err := m.opts.Connections.DonattyConnection(ctx, t.p.ID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return screen{}, err
	}
	if conn.Account.DonatePageURL == "" {
		v.note = "Donatty уже отключён, ссылка осталась прежней."
		return m.reload(ctx, v, t, (*Menu).home)
	}
	if err := m.opts.Profiles.SetDonateURL(ctx, t.p.ID, conn.Account.DonatePageURL, false); err != nil {
		return screen{}, err
	}
	v.note = m.refresh(ctx, t.p.ID, "✅ Ссылка заменена на страницу Donatty.")
	return m.reload(ctx, v, t, (*Menu).home)
}

func (m *Menu) disconnectDonatty(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	err := m.opts.Donatty.Disconnect(ctx, t.p.ID)
	v.note = "✅ Donatty отключён. Ссылка на донат осталась."
	switch {
	case errors.Is(err, domain.ErrNotFound):
		v.note = "Donatty уже отключён."
	case err != nil:
		if _, readErr := m.opts.Connections.DonattyConnection(ctx, t.p.ID); !errors.Is(readErr, domain.ErrNotFound) {
			return screen{}, err // the connection is still there
		}
		v.note = "Donatty отключён, бот стёр ключи доступа.\n" + textRevokeByHand
	}
	v.note = m.refresh(ctx, t.p.ID, v.note)
	return m.reload(ctx, v, t, (*Menu).settingsScreen)
}

// channelChosen connects the channel picked with the system button. The
// request ID is the profile ID, so the choice survives a restart.
func (m *Menu) channelChosen(ctx context.Context, v *visit, shared *models.ChatShared) (screen, error) {
	v.keyboard = true
	m.hideKeyboard(ctx, v)
	t, err := m.access(ctx, v.userID, int64(shared.RequestID), true)
	if err != nil {
		return screen{}, err
	}
	v.profileID = t.p.ID
	refuse := func(note string) (screen, error) {
		v.note = note
		if t.p.SetupStep != domain.StepDone {
			return m.entry(ctx, v, t)
		}
		return settings(t), nil
	}
	bot, err := m.opts.Messenger.BotMember(ctx, shared.ChatID)
	if errors.Is(err, domain.ErrNoRights) || err == nil && !bot.CanPublish() {
		return refuse(textBotRights)
	}
	if err != nil {
		return screen{}, err
	}
	// Without this check posts could be sent to a foreign channel (FR-10).
	user, err := m.opts.Messenger.Member(ctx, shared.ChatID, v.userID)
	if err != nil && !errors.Is(err, domain.ErrNoRights) {
		return screen{}, err
	}
	if err != nil || !user.Admin {
		return refuse("❌ Подключить канал может только его администратор, а вы им не являетесь. Прежние настройки сохранены.")
	}
	title := truncate(shared.Title, 128)
	if title == "" {
		title = "Без названия"
	}
	save := func(ctx context.Context) error {
		return m.opts.Profiles.SetTelegramChannel(ctx, t.p.ID, shared.ChatID, title)
	}
	note := fmt.Sprintf("✅ Канал «%s» подключён.", html.EscapeString(title))
	if t.p.TelegramChannelID != 0 && t.p.TelegramChannelID != shared.ChatID {
		note, err = m.change(ctx, t.p.ID, note, save)
	} else if err = save(ctx); err == nil {
		note = m.refresh(ctx, t.p.ID, note)
	}
	if err != nil {
		return screen{}, err
	}
	if err := m.advance(ctx, t.p, domain.StepChannel, domain.StepDonation); err != nil {
		return screen{}, err
	}
	m.log.InfoContext(ctx, "channel connected", logging.Event("channel_connected"), logging.Profile(t.p.ID))
	v.note = note
	return m.reload(ctx, v, t, (*Menu).settingsScreen)
}

func (m *Menu) removeAdmin(ctx context.Context, v *visit, t target, userID int64) (screen, error) {
	err := m.opts.Members.RemoveAdmin(ctx, t.p.ID, userID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return screen{}, err
	}
	m.log.InfoContext(ctx, "administrator removed", logging.Event("admin_removed"), logging.Profile(t.p.ID))
	v.note = "✅ Администратор удалён."
	return m.adminsScreen(ctx, v, t, 0)
}

func (m *Menu) transfer(ctx context.Context, v *visit, t target, userID int64) (screen, error) {
	err := m.opts.Members.TransferOwnership(ctx, t.p.ID, v.userID, userID, m.opts.Limits.PerUser)
	switch {
	case errors.Is(err, domain.ErrUserProfileLimit):
		v.note = "❌ У этого администратора уже максимум своих профилей, владение передать нельзя."
		return m.adminsScreen(ctx, v, t, 0)
	case errors.Is(err, domain.ErrNotFound):
		v.note = "❌ Этот человек больше не администратор профиля."
		return m.adminsScreen(ctx, v, t, 0)
	case err != nil:
		return screen{}, err
	}
	m.log.InfoContext(ctx, "ownership transferred", logging.Event("owner_changed"), logging.Profile(t.p.ID))
	_ = m.tell(ctx, userID, domain.Message{
		HTML:     fmt.Sprintf("👑 Теперь вы владелец профиля «%s».", profileTitle(t.p)),
		Keyboard: domain.Keyboard{{{Text: "Открыть профиль", Data: data("home", t.p.ID)}}},
	})
	v.note = "✅ Владение передано. Вы остались администратором."
	t.role = domain.RoleAdmin
	return m.home(ctx, v, t, 0)
}

func (m *Menu) deleteProfile(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	revoked := true
	postRemoved, err := m.opts.Posts.Delete(ctx, t.p.ID, func(ctx context.Context) error {
		if err := m.opts.Donatty.Disconnect(ctx, t.p.ID); err != nil && !errors.Is(err, domain.ErrNotFound) {
			revoked = false
			m.log.WarnContext(ctx, "donatty was not revoked", logging.Event("donatty_not_revoked"), logging.Profile(t.p.ID), logging.Err(err))
		}
		return m.opts.Profiles.DeleteProfile(ctx, t.p.ID)
	})
	if err != nil {
		return screen{}, err
	}
	v.profileID = 0
	v.note = fmt.Sprintf("🗑 Профиль «%s» удалён.", profileTitle(t.p))
	if !postRemoved {
		v.note += "\n⚠️ Пост в канале убрать не удалось, удалите его вручную."
	}
	if !revoked {
		v.note += "\n⚠️ " + textRevokeByHand
	}
	return m.start(ctx, v), nil
}
