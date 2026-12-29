package menu

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/LordPanda95/twitch-tg-notify/internal/domain"
	"github.com/LordPanda95/twitch-tg-notify/internal/logging"
)

const newProfileName = "Новый профиль"

func profileTitle(p domain.Profile) string {
	if p.TwitchLogin == "" {
		return newProfileName
	}
	return html.EscapeString(p.TwitchLogin)
}

func back(action string, args ...int64) []domain.Button {
	return []domain.Button{{Text: buttonBack, Data: data(action, args...)}}
}

// parent is where the back button of a setting leads.
func parent(p domain.Profile) []domain.Button {
	if p.SetupStep != domain.StepDone {
		return []domain.Button{{Text: buttonBack, Data: data("wiz", p.ID)}}
	}
	return back("set", p.ID)
}

func (m *Menu) operatorRow(userID int64) domain.Keyboard {
	if !m.opts.Operator.IsOperator(userID) {
		return nil
	}
	return domain.Keyboard{{{Text: "🛠 Оператор", Data: domain.OperatorPrefix + "home"}}}
}

func (m *Menu) listScreen(v *visit, list []domain.ProfileRole) screen {
	s := screen{html: "<b>Ваши профили</b>\n\n🟢 включён, ⏸ выключен, ⛔ заблокирован"}
	if len(list) == 0 {
		s.html = textWelcome
	}
	for _, p := range list {
		name := p.Profile.TwitchLogin
		if name == "" {
			name = newProfileName
		}
		s.kb = append(s.kb, []domain.Button{{Text: statusIcon(p.Profile) + " " + name, Data: data("home", p.Profile.ID)}})
	}
	s.kb = append(s.kb, []domain.Button{{Text: "➕ Новый профиль", Data: "new"}}, []domain.Button{{Text: "❓ Помощь", Data: data("help", 0, helpIndex)}})
	s.kb = append(s.kb, m.operatorRow(v.userID)...)
	return s
}

func statusIcon(p domain.Profile) string {
	switch {
	case p.Blocked:
		return "⛔"
	case p.Enabled:
		return "🟢"
	}
	return "⏸"
}

// problem is what the main screen reports first, with a button that helps.
func (m *Menu) problem(t target, st domain.StreamState, donatty domain.DonattyStatus) (string, []domain.Button) {
	id := t.p.ID
	fix := func(text, action string) []domain.Button {
		if !t.owner() {
			return nil // only the owner can fix it
		}
		return []domain.Button{{Text: text, Data: data(action, id)}}
	}
	switch {
	case t.p.Blocked:
		return "⛔ Профиль заблокирован оператором, посты не публикуются.", nil
	case t.p.SetupStep != domain.StepDone:
		return "⚠️ Настройка не закончена.", []domain.Button{{Text: "▶️ Продолжить настройку", Data: data("wiz", id)}}
	case t.p.TwitchUserID == "":
		return "⚠️ Не подключён Twitch.", fix("🎮 Подключить Twitch", "tw")
	case t.p.TelegramChannelID == 0:
		return "⚠️ Не выбран Telegram-канал.", fix("📢 Выбрать канал", "ch")
	case !t.p.ChannelOK:
		return "⚠️ У бота нет прав в канале, посты приостановлены.", []domain.Button{{Text: "🔄 Проверить права", Data: data("chk", id)}}
	case t.p.Enabled && st.IsLive && !st.HasPost() && !st.PostRemoved && st.SendAttempts > 1:
		return "⚠️ Telegram дважды не подтвердил публикацию. Проверьте канал: пост мог появиться.", fix("🔁 Опубликовать ещё раз", "again")
	case donatty == domain.DonattyReconnectRequired:
		return "⚠️ Donatty отключился, прогресс цели не показывается.", fix("💰 Переподключить Donatty", "don")
	}
	return "", nil
}

func (m *Menu) donattyStatus(ctx context.Context, profileID int64) (domain.DonattyConnection, error) {
	conn, err := m.opts.Connections.DonattyConnection(ctx, profileID)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.DonattyConnection{}, nil
	}
	return conn, err
}

// home is the main screen of a profile.
func (m *Menu) home(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	st, err := m.opts.States.StreamState(ctx, t.p.ID)
	if err != nil {
		return screen{}, err
	}
	conn, err := m.donattyStatus(ctx, t.p.ID)
	if err != nil {
		return screen{}, err
	}
	var b strings.Builder
	var s screen
	problem, fix := m.problem(t, st, conn.Status)
	if problem != "" {
		b.WriteString(problem + "\n\n")
	}
	if fix != nil {
		s.kb = append(s.kb, fix)
	}
	state := "бот выключен"
	switch {
	case t.p.Blocked:
		state = "заблокирован"
	case t.p.Enabled:
		state = "бот включён"
	}
	fmt.Fprintf(&b, "%s <b>%s</b> — %s\n", statusIcon(t.p), profileTitle(t.p), state)
	if t.p.Tracked() {
		b.WriteString("Стрим: " + streamText(st, m.opts.Now()) + "\n")
	}
	channel := "не выбран"
	if t.p.TelegramChannelID != 0 {
		channel = "«" + html.EscapeString(t.p.TelegramChannelTitle) + "»"
	}
	b.WriteString("Канал: " + channel + "\nDonatty: " + donattyText(conn.Status))
	s.html = b.String()

	id := t.p.ID
	s.kb = append(s.kb, []domain.Button{{Text: "⚙️ Настройки", Data: data("set", id)}, {Text: "👁 Предпросмотр", Data: data("pv", id)}})
	help := domain.Button{Text: "❓ Помощь", Data: data("help", id, helpIndex)}
	switch {
	case t.p.Enabled:
		s.kb = append(s.kb, []domain.Button{{Text: "⏸ Выключить", Data: data("off", id)}, help})
	case t.p.Configured() && !t.p.Blocked:
		s.kb = append(s.kb, []domain.Button{{Text: "▶️ Включить", Data: data("on", id)}, help})
	default:
		s.kb = append(s.kb, []domain.Button{help})
	}
	s.kb = append(s.kb, []domain.Button{{Text: "🔀 Сменить профиль", Data: "list"}})
	s.kb = append(s.kb, m.operatorRow(v.userID)...)
	return s, nil
}

func streamText(st domain.StreamState, now time.Time) string {
	if !st.IsLive {
		return "не идёт"
	}
	if st.StartedAt.IsZero() || now.Before(st.StartedAt) {
		return "идёт"
	}
	minutes := int(now.Sub(st.StartedAt).Minutes())
	if minutes < 60 {
		return fmt.Sprintf("идёт %d мин", minutes)
	}
	return fmt.Sprintf("идёт %d ч %d мин", minutes/60, minutes%60)
}

func donattyText(status domain.DonattyStatus) string {
	switch status {
	case domain.DonattyActive, domain.DonattyRefreshing:
		return "подключён"
	case domain.DonattyReconnectRequired:
		return "нужно переподключить"
	}
	return "не подключён"
}

// settings shows only the buttons the role may use.
func settings(t target) screen {
	id := t.p.ID
	goal := "🎯 Прогресс: выкл"
	if t.p.GoalEnabled {
		goal = "🎯 Прогресс: вкл"
	}
	b := func(text, action string) domain.Button { return domain.Button{Text: text, Data: data(action, id)} }
	s := screen{html: "⚙️ <b>Настройки</b> — " + profileTitle(t.p)}
	if t.owner() {
		s.kb = domain.Keyboard{
			{b("🎮 Twitch", "tw"), b("📢 Telegram-канал", "ch")},
			{b("💰 Donatty", "don"), b("🔗 Ссылка на донат", "link")},
			{b(goal, "goal"), b("✏️ Текст поста", "text")},
			{b("🖼 Запасная картинка", "img"), b("👥 Администраторы", "adm")},
			{b("🗑 Удалить профиль", "del")},
		}
	} else {
		s.html += "\n\nКаналы, донат и администраторов меняет владелец."
		s.kb = domain.Keyboard{{b(goal, "goal"), b("✏️ Текст поста", "text")}, {b("🖼 Запасная картинка", "img")}}
	}
	s.kb = append(s.kb, back("home", id))
	return s
}

// entry shows the current step of the wizard or the main screen.
func (m *Menu) entry(ctx context.Context, v *visit, t target) (screen, error) {
	id := t.p.ID
	step, section := 0, 0
	var text string
	var kb domain.Keyboard
	switch t.p.SetupStep {
	case domain.StepTwitch:
		step, section = 1, helpTwitch
		text = "<b>Twitch-канал</b>\n\nВойдите через Twitch, чтобы бот узнал ваш канал."
		kb = domain.Keyboard{{{Text: "🎮 Подключить Twitch", Data: data("tw", id)}}}
	case domain.StepChannel:
		step, section = 2, helpChannel
		text = "<b>Telegram-канал</b>\n\nВыберите канал, куда публиковать посты. Telegram предложит добавить туда бота администратором."
		kb = domain.Keyboard{{{Text: "📢 Выбрать канал", Data: data("ch", id)}}}
	case domain.StepDonation:
		step, section = 3, helpDonatty
		text = "<b>Донат</b>\n\nПод постом может быть кнопка доната. Этот шаг можно пропустить и вернуться к нему в настройках."
		if m.opts.Donatty.Enabled() {
			kb = append(kb, []domain.Button{{Text: "💰 Подключить Donatty", Data: data("don", id)}})
		}
		kb = append(kb, []domain.Button{{Text: "🔗 Указать ссылку вручную", Data: data("link", id)}},
			[]domain.Button{{Text: "Пропустить", Data: data("skip", id)}})
	case domain.StepPreview:
		step, section = 4, helpPost
		text = "<b>Предпросмотр</b>\n\nПосмотрите, как будет выглядеть пост."
		kb = domain.Keyboard{{{Text: "👁 Показать пример", Data: data("pv", id)}}}
	case domain.StepEnable:
		step, section = 5, helpTrouble
		text = "<b>Включение</b>\n\nВсё готово. Включите бота, и он опубликует пост, когда начнётся стрим. Текст поста и запасную картинку можно поменять в настройках."
		kb = domain.Keyboard{{{Text: "▶️ Включить", Data: data("on", id)}}, {{Text: "👁 Показать пример ещё раз", Data: data("pv", id)}}}
	default:
		return m.home(ctx, v, t, 0)
	}
	if step <= 3 && !t.owner() {
		text += "\n\nЭтот шаг выполняет владелец профиля."
		kb = nil
	}
	kb = append(kb, []domain.Button{{Text: buttonWhere, Data: data("help", id, int64(section))}, {Text: buttonCancel, Data: data("home", id)}})
	return screen{html: fmt.Sprintf("Шаг %d из 5. %s", step, text), kb: kb}, nil
}

// loginLink creates a one-time address of the sign-in page (FR-15, FR-19).
func (m *Menu) loginLink(ctx context.Context, provider domain.Provider, t target, userID int64) (string, error) {
	code := domain.NewCode()
	err := m.opts.Logins.CreateLogin(ctx, domain.HashCode(code), domain.Login{
		Provider: provider, ProfileID: t.p.ID, TelegramID: userID, ExpiresAt: m.opts.Now().Add(loginTTL),
	})
	if err != nil {
		return "", err
	}
	return m.opts.PublicURL + "/connect/" + code, nil
}

func forwardText(link string) string {
	return "\n\nЕсли входит сам стример, перешлите ему эту ссылку. Она одноразовая и действует 30 минут:\n<code>" + link + "</code>"
}

func (m *Menu) twitchScreen(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	link, err := m.loginLink(ctx, domain.ProviderTwitch, t, v.userID)
	if err != nil {
		return screen{}, err
	}
	text := "🎮 <b>Twitch</b>\n\nКанал пока не подключён."
	if t.p.TwitchUserID != "" {
		text = "🎮 <b>Twitch</b>\n\nПодключён канал <b>" + profileTitle(t.p) + "</b>. Чтобы сменить его, войдите под другим аккаунтом. Пост старого канала будет убран."
	}
	return screen{html: text + forwardText(link), kb: domain.Keyboard{
		{{Text: "🎮 Войти через Twitch", URL: link}},
		{{Text: buttonWhere, Data: data("help", t.p.ID, helpTwitch)}},
		parent(t.p),
	}}, nil
}

func (m *Menu) channelScreen(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	id, err := m.opts.Messenger.RequestChannel(ctx, v.chatID, domain.ChannelRequest{
		Text: "Выберите канал кнопкой внизу 👇", ButtonText: "📢 Выбрать канал", CancelText: buttonCancel,
		RequestID: int32(t.p.ID), // #nosec G115 -- there are at most hundreds of profiles
	})
	if err != nil {
		return screen{}, err
	}
	v.keyboard, v.requestID = true, id
	text := "📢 <b>Telegram-канал</b>\n\n"
	if t.p.TelegramChannelID != 0 {
		text += "Сейчас выбран «" + html.EscapeString(t.p.TelegramChannelTitle) + "». При смене канала пост из старого будет убран.\n\n"
	}
	return screen{html: text + "Нажмите «📢 Выбрать канал» под полем ввода. Если канала нет в списке, проверьте, что вы его администратор и можете публиковать, изменять и удалять сообщения.",
		kb: domain.Keyboard{{{Text: buttonWhere, Data: data("help", t.p.ID, helpChannel)}}, parent(t.p)}}, nil
}

func (m *Menu) donattyScreen(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	conn, err := m.donattyStatus(ctx, t.p.ID)
	if err != nil {
		return screen{}, err
	}
	s := screen{html: "💰 <b>Donatty</b>\n\n"}
	manual := []domain.Button{{Text: "🔗 Указать ссылку вручную", Data: data("link", t.p.ID)}}
	var off []domain.Button
	button := "💰 Подключить Donatty"
	switch conn.Status {
	case "":
		s.html += "Не подключён. После входа ссылка на донат заполнится сама, а на кнопке появится прогресс цели."
	case domain.DonattyReconnectRequired:
		s.html += "Доступ к аккаунту <b>" + html.EscapeString(conn.Account.DisplayName) + "</b> пропал, войдите ещё раз."
		button = "💰 Переподключить"
	default:
		s.html += "Подключён аккаунт <b>" + html.EscapeString(conn.Account.DisplayName) + "</b>."
		button = "💰 Войти заново"
	}
	if conn.Status != "" {
		off = []domain.Button{{Text: "Отключить", Data: data("donoff", t.p.ID)}}
	}
	free, err := m.opts.Connections.DonattySlotFree(ctx, t.p.ID, m.opts.DonattyLimit)
	if err != nil {
		return screen{}, err
	}
	switch {
	case !m.opts.Donatty.Enabled():
		s.html += "\n\nСейчас этот бот не подключает Donatty, но ссылку на донат можно указать вручную."
	case !free:
		s.html += "\n\nСейчас достигнут лимит подключений. Попробуйте позже или укажите ссылку вручную, без прогресса цели."
	default:
		link, err := m.loginLink(ctx, domain.ProviderDonatty, t, v.userID)
		if err != nil {
			return screen{}, err
		}
		s.html += forwardText(link)
		s.kb = append(s.kb, []domain.Button{{Text: button, URL: link}})
	}
	if off != nil {
		s.kb = append(s.kb, off)
	}
	s.kb = append(s.kb, manual, []domain.Button{{Text: buttonWhere, Data: data("help", t.p.ID, helpDonatty)}}, parent(t.p))
	return s, nil
}

func confirm(text, yes, action string, no []domain.Button, args ...int64) screen {
	return screen{html: text, kb: domain.Keyboard{{{Text: yes, Data: data(action, args...)}}, {{Text: buttonCancel, Data: no[0].Data}}}}
}

func (m *Menu) confirmDisconnect(_ context.Context, _ *visit, t target, _ int64) (screen, error) {
	return confirm("Отключить Donatty? Прогресс цели пропадёт, ссылка на донат останется.", "Да, отключить", "donoffy", back("don", t.p.ID), t.p.ID), nil
}

func (m *Menu) donateURLScreen(_ context.Context, v *visit, t target, _ int64) (screen, error) {
	v.input = input{kind: inputDonateURL, profileID: t.p.ID}
	s := screen{html: "🔗 <b>Ссылка на донат</b>\n\n"}
	if t.p.DonateURL == "" {
		s.html += "Не задана, кнопки доната в посте нет."
	} else {
		s.html += "Сейчас: " + html.EscapeString(t.p.DonateURL)
		s.kb = append(s.kb, []domain.Button{{Text: "Удалить ссылку", Data: data("linkdel", t.p.ID)}})
	}
	s.html += "\n\nОтправьте новую ссылку сообщением. Она должна начинаться с <code>https://</code>."
	s.kb = append(s.kb, []domain.Button{{Text: buttonWhere, Data: data("help", t.p.ID, helpDonatty)}}, parent(t.p))
	return s, nil
}

func (m *Menu) templateScreen(_ context.Context, v *visit, t target, _ int64) (screen, error) {
	v.input = input{kind: inputTemplate, profileID: t.p.ID}
	s := screen{html: "✏️ <b>Текст поста</b>\n\nСейчас:\n<pre>" + html.EscapeString(truncate(t.p.PostTemplate, 1500)) + "</pre>\n\n" +
		"Отправьте новый текст сообщением. Переменные: <code>{stream}</code>, <code>{channel}</code>, <code>{title}</code>, <code>{game}</code>, <code>{url}</code>. " +
		"Подробности в разделе «Где это взять?»."}
	if t.p.PostTemplate != domain.DefaultPostTemplate {
		s.kb = append(s.kb, []domain.Button{{Text: "↩️ Вернуть исходный", Data: data("textdef", t.p.ID)}})
	}
	s.kb = append(s.kb, []domain.Button{{Text: buttonWhere, Data: data("help", t.p.ID, helpPost)}}, parent(t.p))
	return s, nil
}

func (m *Menu) imageScreen(_ context.Context, v *visit, t target, _ int64) (screen, error) {
	v.input = input{kind: inputImage, profileID: t.p.ID}
	s := screen{html: "🖼 <b>Запасная картинка</b>\n\nОбычно в посте скриншот стрима. Если получить его не удалось, например в первые минуты стрима, бот ставит запасную картинку.\n\nСейчас это стандартная заставка. Чтобы поставить свою, отправьте её как фото."}
	if t.p.CustomImageFileID != "" {
		s.html = "🖼 <b>Запасная картинка</b>\n\nОбычно в посте скриншот стрима. Если получить его не удалось, например в первые минуты стрима, бот ставит запасную картинку.\n\nСейчас это ваша картинка. Чтобы заменить её, отправьте другую как фото."
		s.kb = append(s.kb, []domain.Button{{Text: "🗑 Убрать свою картинку", Data: data("imgdef", t.p.ID)}})
	}
	s.kb = append(s.kb, []domain.Button{{Text: buttonWhere, Data: data("help", t.p.ID, helpPost)}}, parent(t.p))
	return s, nil
}

func (m *Menu) adminsScreen(ctx context.Context, _ *visit, t target, _ int64) (screen, error) {
	members, err := m.opts.Members.Members(ctx, t.p.ID)
	if err != nil {
		return screen{}, err
	}
	var b strings.Builder
	b.WriteString("👥 <b>Администраторы</b>\n\n")
	var kb domain.Keyboard
	for _, a := range members {
		if a.Role == domain.RoleOwner {
			fmt.Fprintf(&b, "👑 %s — владелец\n", html.EscapeString(a.Name))
			continue
		}
		fmt.Fprintf(&b, "👤 %s\n", html.EscapeString(a.Name))
		kb = append(kb, []domain.Button{
			{Text: "👑 " + truncate(a.Name, 20), Data: data("own", t.p.ID, a.TelegramID)},
			{Text: "✖️ " + truncate(a.Name, 20), Data: data("rm", t.p.ID, a.TelegramID)},
		})
	}
	if len(kb) == 0 {
		b.WriteString("\nПомощников пока нет.")
	} else {
		b.WriteString("\n👑 — передать владение, ✖️ — удалить.")
	}
	kb = append(kb, []domain.Button{{Text: "➕ Пригласить", Data: data("inv", t.p.ID)}}, back("set", t.p.ID))
	return screen{html: b.String(), kb: kb}, nil
}

func (m *Menu) invite(ctx context.Context, _ *visit, t target, _ int64) (screen, error) {
	name, err := m.opts.Messenger.BotUsername(ctx)
	if err != nil {
		return screen{}, err
	}
	code := domain.NewCode()
	if err := m.opts.Members.CreateInvite(ctx, t.p.ID, domain.HashCode(code), m.opts.Now().Add(inviteTTL)); err != nil {
		return screen{}, err
	}
	link := "https://t.me/" + name + "?start=" + invitePrefix + code
	return screen{
		html: "➕ <b>Приглашение</b>\n\nОтправьте эту ссылку помощнику. Она сработает один раз в течение 24 часов:\n<code>" + link +
			"</code>\n\nПомощник сможет менять текст, запасную картинку и прогресс цели, включать и выключать бота.",
		kb: domain.Keyboard{back("adm", t.p.ID)},
	}, nil
}

// admin finds an administrator named in untrusted callback data.
func (m *Menu) admin(ctx context.Context, t target, userID int64) (domain.Member, error) {
	members, err := m.opts.Members.Members(ctx, t.p.ID)
	if err != nil {
		return domain.Member{}, err
	}
	for _, a := range members {
		if a.TelegramID == userID && a.Role == domain.RoleAdmin {
			return a, nil
		}
	}
	return domain.Member{}, domain.ErrForbidden
}

func (m *Menu) confirmRemove(ctx context.Context, _ *visit, t target, userID int64) (screen, error) {
	a, err := m.admin(ctx, t, userID)
	if err != nil {
		return screen{}, err
	}
	return confirm("Удалить администратора <b>"+html.EscapeString(a.Name)+"</b>?", "Да, удалить", "rmy", back("adm", t.p.ID), t.p.ID, userID), nil
}

func (m *Menu) confirmTransfer(ctx context.Context, _ *visit, t target, userID int64) (screen, error) {
	a, err := m.admin(ctx, t, userID)
	if err != nil {
		return screen{}, err
	}
	return confirm("Передать владение профилем <b>"+html.EscapeString(a.Name)+"</b>? Вы останетесь администратором, а вернуть владение сможет только новый владелец.",
		"Да, передать", "owny", back("adm", t.p.ID), t.p.ID, userID), nil
}

func (m *Menu) confirmDelete(_ context.Context, _ *visit, t target, _ int64) (screen, error) {
	return confirm("🗑 Удалить профиль <b>"+profileTitle(t.p)+"</b>?\n\nБот уберёт пост, отзовёт доступ к Donatty и сотрёт все настройки. Отменить это нельзя.",
		"Да, удалить навсегда", "dely", back("set", t.p.ID), t.p.ID), nil
}

// preview sends an example of the post to the private chat.
func (m *Menu) preview(ctx context.Context, v *visit, t target, _ int64) (screen, error) {
	st, err := m.opts.States.StreamState(ctx, t.p.ID)
	if err != nil {
		return screen{}, err
	}
	d := domain.PostData{
		Template: t.p.PostTemplate, ChannelLogin: t.p.TwitchLogin, ChannelName: t.p.TwitchLogin,
		Title: "Название стрима", Game: "Категория", DonateURL: t.p.DonateURL,
	}
	if d.ChannelLogin == "" {
		d.ChannelLogin, d.ChannelName = "twitch", "Ваш канал"
	}
	if st.IsLive {
		d.Title, d.Game = st.Title, st.Game
	}
	if t.p.GoalEnabled {
		d.DonateText = st.GoalText
	}
	post, err := m.opts.Publisher.Render(d)
	if err != nil {
		return screen{}, err
	}
	if _, err := m.opts.Publisher.Send(ctx, v.chatID, post, domain.Image{FileID: t.p.CustomImageFileID}); err != nil {
		return screen{}, err
	}
	if err := m.advance(ctx, t.p, domain.StepPreview, domain.StepEnable); err != nil {
		return screen{}, err
	}
	v.note = "👆 Так будет выглядеть пост. Во время стрима вместо этой картинки будет скриншот, если его удастся получить."
	v.menuID, v.messageID = v.messageID, 0 // the menu moves below the example
	m.log.InfoContext(ctx, "preview sent", logging.Event("preview_sent"), logging.Profile(t.p.ID))
	return m.reload(ctx, v, t, (*Menu).home)
}

// help shows the list of sections or one of them. The profile is only used by
// the back button, whose rights are checked when it is pressed.
func (m *Menu) help(v *visit, section, profileID int64) screen {
	footer := fmt.Sprintf("\n\nВаш Telegram ID: <code>%d</code>", v.userID)
	home := back("list")
	if profileID != 0 {
		home = back("wiz", profileID)
	}
	if section >= 1 && section <= int64(len(helpSections)) {
		return screen{html: helpSections[section-1].html + footer, kb: domain.Keyboard{
			{{Text: "📚 Все разделы", Data: data("help", profileID, helpIndex)}}, home,
		}}
	}
	s := screen{html: "❓ <b>Помощь</b>\n\nВыберите раздел." + footer}
	for i, h := range helpSections {
		s.kb = append(s.kb, []domain.Button{{Text: h.button, Data: data("help", profileID, int64(i+1))}})
	}
	s.kb = append(s.kb, home)
	return s
}
